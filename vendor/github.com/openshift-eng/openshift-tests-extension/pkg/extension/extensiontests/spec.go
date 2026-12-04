package extensiontests

import (
	"context"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/checker/decls"
	"github.com/google/cel-go/common/types"

	"github.com/openshift-eng/openshift-tests-extension/pkg/dbtime"
	"github.com/openshift-eng/openshift-tests-extension/pkg/flags"
)

// Walk iterates over all test specs, and executions the function provided. The test spec can be mutated.
func (specs ExtensionTestSpecs) Walk(walkFn func(*ExtensionTestSpec)) ExtensionTestSpecs {
	for i := range specs {
		walkFn(specs[i])
	}

	return specs
}

type SelectFunction func(spec *ExtensionTestSpec) bool

// Select filters the ExtensionTestSpecs to only those that match the provided SelectFunction
func (specs ExtensionTestSpecs) Select(selectFn SelectFunction) ExtensionTestSpecs {
	filtered := ExtensionTestSpecs{}
	for _, spec := range specs {
		if selectFn(spec) {
			filtered = append(filtered, spec)
		}
	}

	return filtered
}

// MustSelect filters the ExtensionTestSpecs to only those that match the provided SelectFunction.
// if no specs are selected, it will throw an error
func (specs ExtensionTestSpecs) MustSelect(selectFn SelectFunction) (ExtensionTestSpecs, error) {
	filtered := specs.Select(selectFn)
	if len(filtered) == 0 {
		return filtered, fmt.Errorf("no specs selected with specified SelectFunctions")
	}

	return filtered, nil
}

// SelectAny filters the ExtensionTestSpecs to only those that match any of the provided SelectFunctions
func (specs ExtensionTestSpecs) SelectAny(selectFns []SelectFunction) ExtensionTestSpecs {
	filtered := ExtensionTestSpecs{}
	for _, spec := range specs {
		for _, selectFn := range selectFns {
			if selectFn(spec) {
				filtered = append(filtered, spec)
				break
			}
		}
	}

	return filtered
}

// MustSelectAny filters the ExtensionTestSpecs to only those that match any of the provided SelectFunctions.
// if no specs are selected, it will throw an error
func (specs ExtensionTestSpecs) MustSelectAny(selectFns []SelectFunction) (ExtensionTestSpecs, error) {
	filtered := specs.SelectAny(selectFns)
	if len(filtered) == 0 {
		return filtered, fmt.Errorf("no specs selected with specified SelectFunctions")
	}

	return filtered, nil
}

// SelectAll filters the ExtensionTestSpecs to only those that match all the provided SelectFunctions
func (specs ExtensionTestSpecs) SelectAll(selectFns []SelectFunction) ExtensionTestSpecs {
	filtered := ExtensionTestSpecs{}
	for _, spec := range specs {
		anyFalse := false
		for _, selectFn := range selectFns {
			if !selectFn(spec) {
				anyFalse = true
				break
			}
		}
		if !anyFalse {
			filtered = append(filtered, spec)
		}
	}

	return filtered
}

// MustSelectAll filters the ExtensionTestSpecs to only those that match all the provided SelectFunctions.
// if no specs are selected, it will throw an error
func (specs ExtensionTestSpecs) MustSelectAll(selectFns []SelectFunction) (ExtensionTestSpecs, error) {
	filtered := specs.SelectAll(selectFns)
	if len(filtered) == 0 {
		return filtered, fmt.Errorf("no specs selected with specified SelectFunctions")
	}

	return filtered, nil
}

// ModuleTestsOnly ensures that ginkgo tests from vendored sources aren't selected. Unfortunately, making
// use of kubernetes test helpers results in the entire Ginkgo suite being initialized (ginkgo loves global state),
// so we need to be careful about which tests we select.
//
// A test is excluded if ALL of its code locations with full paths are external (vendored or from external test
// suites). If at least one code location with a full path is from the local module, the test is included, because
// local tests may legitimately call helper functions from vendored test frameworks.
func ModuleTestsOnly() SelectFunction {
	return func(spec *ExtensionTestSpec) bool {
		hasLocalCode := false

		for _, cl := range spec.CodeLocations {
			// Short-form code locations (e.g., "set up framework | framework.go:200") are ignored in this determination.
			if !strings.Contains(cl, "/") {
				continue
			}

			// If this code location is not external (vendored or k8s test), it's local code
			if !(strings.Contains(cl, "/vendor/") || strings.HasPrefix(cl, "k8s.io/kubernetes")) {
				hasLocalCode = true
				break
			}
		}

		// Include the test only if it has at least one local code location
		return hasLocalCode
	}
}

// AllTestsIncludingVendored is an alternative to ModuleTestsOnly, which would explicitly opt-in
// to including vendored tests.
func AllTestsIncludingVendored() SelectFunction {
	return func(spec *ExtensionTestSpec) bool {
		return true
	}
}

// NameContains returns a function that selects specs whose name contains the provided string
func NameContains(name string) SelectFunction {
	return func(spec *ExtensionTestSpec) bool {
		return strings.Contains(spec.Name, name)
	}
}

// NameContainsAll returns a function that selects specs whose name contains each of the provided contents strings
func NameContainsAll(contents ...string) SelectFunction {
	return func(spec *ExtensionTestSpec) bool {
		for _, content := range contents {
			if !strings.Contains(spec.Name, content) {
				return false
			}
		}
		return true
	}
}

// HasLabel returns a function that selects specs with the provided label
func HasLabel(label string) SelectFunction {
	return func(spec *ExtensionTestSpec) bool {
		return spec.Labels.Has(label)
	}
}

// HasTagWithValue returns a function that selects specs containing a tag with the provided key and value
func HasTagWithValue(key, value string) SelectFunction {
	return func(spec *ExtensionTestSpec) bool {
		return spec.Tags[key] == value
	}
}

// WithLifecycle returns a function that selects specs with the provided Lifecycle
func WithLifecycle(lifecycle Lifecycle) SelectFunction {
	return func(spec *ExtensionTestSpec) bool {
		return spec.Lifecycle == lifecycle
	}
}

func (specs ExtensionTestSpecs) Names() []string {
	var names []string
	for _, spec := range specs {
		names = append(names, spec.Name)
	}
	return names
}

// Run executes all the specs in parallel, up to maxConcurrent at the same time. Results
// are written to the given ResultWriter after each spec has completed execution. Hooks
// run in the following order per spec: BeforeSpawn (only before RunParallel), BeforeEach,
// test execution, AfterEach. BeforeAll runs once before any spec; AfterAll runs once after
// all specs complete. "Each" and "Spawn" hooks must be thread safe.
// Returns an error if any test spec failed, indicating the quantity of failures.
//
// Tests are scheduled using isolation-aware scheduling that respects conflicts, taints, and
// tolerations defined in each spec's Resources.Isolation field.
func (specs ExtensionTestSpecs) Run(ctx context.Context, w ResultWriter, maxConcurrent int, opts ...SchedulerOption) ([]*ExtensionTestResult, error) {
	// If we have only a single spec to run, we do that differently than running multiple.
	// Multiple specs can run in parallel and do so by exec-ing back into the binary with `run-test`
	// with a single test to execute. This means that to avoid infinite recursion, when requesting a
	// single test to run we need to run it in process.
	runSingleSpec := len(specs) == 1
	return specs.execute(w, opts, func(scheduler Scheduler, recorder *resultRecorder) {
		runScheduled(ctx, scheduler, maxConcurrent, runSingleSpec, recorder)
	})
}

// SharedOrderedGroup returns the ordered group when there is more than one spec, all of them are members
// of the same group, and every one of them has a group runner. Otherwise it returns nil.
func (specs ExtensionTestSpecs) SharedOrderedGroup() *OrderedGroup {
	if len(specs) < 2 {
		return nil
	}
	for _, spec := range specs {
		if spec == nil { // specs[0] is checked first, before it's dereferenced below
			return nil
		}
		group := spec.OrderedGroup
		if group == nil || group.Run == nil || group.ID == "" || group.ID != specs[0].OrderedGroup.ID {
			return nil
		}
	}
	return specs[0].OrderedGroup
}

// OrderedGroupMembers is an ordered group and the number of its members in a set of specs.
type OrderedGroupMembers struct {
	Group *OrderedGroup
	Count int
}

// OrderedGroupsWithMultipleMembers returns the ordered groups that have two or more members among the
// specs, in the order in which they first appear. Members without a group ID are ignored. A group with a
// single member is fine to run on its own, so it isn't returned.
//
// Runners that execute every spec in its own process (like run-suite) can't run such groups correctly,
// because state shared by a group is lost, and should refuse them. Run doesn't check this itself, since
// run-test with several names still goes through it.
func (specs ExtensionTestSpecs) OrderedGroupsWithMultipleMembers() []OrderedGroupMembers {
	var groups []*OrderedGroupMembers
	byID := map[string]*OrderedGroupMembers{}
	for _, spec := range specs {
		if spec == nil || spec.OrderedGroup == nil || spec.OrderedGroup.ID == "" {
			continue
		}
		g, ok := byID[spec.OrderedGroup.ID]
		if !ok {
			g = &OrderedGroupMembers{Group: spec.OrderedGroup}
			byID[spec.OrderedGroup.ID] = g
			groups = append(groups, g)
		}
		g.Count++
	}

	var result []OrderedGroupMembers
	for _, g := range groups {
		if g.Count >= 2 {
			result = append(result, *g)
		}
	}
	return result
}

// RunOrderedGroup runs the specs, which must all be members of one ordered group (see SharedOrderedGroup),
// together in this process with a single OrderedGroup.Run call, so state shared by the group is set up
// once. This is what `run-test -n a -n b` does for the members of a group; Run never groups specs.
// BeforeAll and AfterAll run once, BeforeEach for every member before the group starts, and AfterEach for
// every member after it has finished. BeforeSpawn doesn't run. A member without a result is reported as
// failed. Returns an error if any test spec failed, like Run.
func (specs ExtensionTestSpecs) RunOrderedGroup(ctx context.Context, w ResultWriter) ([]*ExtensionTestResult, error) {
	group := specs.SharedOrderedGroup()
	if group == nil {
		return nil, fmt.Errorf("specs are not two or more members of one ordered group")
	}
	return specs.execute(w, nil, func(_ Scheduler, recorder *resultRecorder) {
		runOrderedGroup(ctx, group, specs, recorder)
	})
}

// execute runs the steps shared by Run and RunOrderedGroup around run: validation, BeforeAll, AfterAll
// and the result summary.
func (specs ExtensionTestSpecs) execute(w ResultWriter, opts []SchedulerOption, run func(Scheduler, *resultRecorder)) ([]*ExtensionTestResult, error) {
	// Create scheduler before BeforeAll hooks so validation errors don't leave
	// setup side effects without cleanup. This also validates the specs (nil, duplicates, resource
	// demands) for ordered groups, which don't dispatch through it.
	scheduler, err := NewScheduler(specs, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create scheduler: %w", err)
	}

	recorder := newResultRecorder(w, len(specs))
	specs.runBeforeAll()
	run(scheduler, recorder)
	specs.runAfterAll()
	return recorder.finish()
}

// runScheduled runs the specs handed out by the scheduler on maxConcurrent workers and returns once all
// of them have completed or ctx is cancelled.
func runScheduled(ctx context.Context, scheduler Scheduler, maxConcurrent int, runSingleSpec bool, recorder *resultRecorder) {
	var wg sync.WaitGroup
	for range maxConcurrent {
		wg.Go(func() {
			for {
				// Get next runnable test from scheduler (blocks until available or done)
				spec := scheduler.GetNextTestToRun(ctx)
				if spec == nil {
					return // No more tests or context cancelled
				}

				func() {
					defer scheduler.MarkTestComplete(spec)

					// BeforeSpawn runs only when this invocation will use RunParallel.
					// Single-spec run-test children execute Run in-process and skip it,
					// even when a custom parent runner does not set SpawnedChildEnv.
					willRunParallel := !runSingleSpec && spec.RunParallel != nil
					if willRunParallel && os.Getenv(SpawnedChildEnv) != "1" {
						runBeforeSpawn(spec)
					}

					runBeforeEach(spec)
					res := runSpec(ctx, spec, runSingleSpec)
					runAfterEach(spec, res)
					recorder.record(spec, res)
				}()
			}
		})
	}
	wg.Wait()
}

// resultRecorder collects the results of one Run invocation: it writes each result as it completes,
// and counts failures by lifecycle. record is safe for concurrent use.
type resultRecorder struct {
	w                   ResultWriter
	results             chan *ExtensionTestResult
	terminalFailures    atomic.Int64
	nonTerminalFailures atomic.Int64
}

func newResultRecorder(w ResultWriter, capacity int) *resultRecorder {
	return &resultRecorder{w: w, results: make(chan *ExtensionTestResult, capacity)}
}

// record does the per-result bookkeeping shared by all execution paths.
func (r *resultRecorder) record(spec *ExtensionTestSpec, res *ExtensionTestResult) {
	if res.Result == ResultFailed {
		if res.Lifecycle.IsTerminal() {
			r.terminalFailures.Add(1)
		} else {
			r.nonTerminalFailures.Add(1)
		}
	}

	// We can't assume the runner will set the name of a test; it may not know it. Even if
	// it does, we may want to modify it (e.g. k8s-tests for annotations currently).
	res.Name = spec.Name
	r.w.Write(res)
	r.results <- res
}

// finish returns the recorded results, and an error if any test with a terminal lifecycle failed. It must
// be called once, after the last record.
func (r *resultRecorder) finish() ([]*ExtensionTestResult, error) {
	close(r.results)
	var results []*ExtensionTestResult
	for res := range r.results {
		results = append(results, res)
	}

	terminalFailCount := r.terminalFailures.Load()
	nonTerminalFailCount := r.nonTerminalFailures.Load()

	// Non-terminal failures don't cause exit 1, but we still log them
	if nonTerminalFailCount > 0 {
		fmt.Fprintf(os.Stderr, "%d informing tests failed (not terminal)\n", nonTerminalFailCount)
	}

	// Only exit with error if terminal lifecycle tests failed
	if terminalFailCount > 0 {
		if nonTerminalFailCount > 0 {
			return results, fmt.Errorf("%d tests failed (%d informing)", terminalFailCount+nonTerminalFailCount, nonTerminalFailCount)
		}
		return results, fmt.Errorf("%d tests failed", terminalFailCount)
	}

	return results, nil
}

// AddBeforeAll adds a function to be run once before all tests start executing.
func (specs ExtensionTestSpecs) AddBeforeAll(fn func()) {
	task := &OneTimeTask{fn: fn}
	specs.Walk(func(spec *ExtensionTestSpec) {
		spec.beforeAll = append(spec.beforeAll, task)
	})
}

// AddAfterAll adds a function to be run once after all tests have finished.
func (specs ExtensionTestSpecs) AddAfterAll(fn func()) {
	task := &OneTimeTask{fn: fn}
	specs.Walk(func(spec *ExtensionTestSpec) {
		spec.afterAll = append(spec.afterAll, task)
	})
}

// AddBeforeSpawn adds a function that receives the test name and configurable spawn options
// immediately before RunParallel. It is skipped when the spec runs in-process and in marked
// spawned run-test children. Env is nil by default; hooks must initialize it before writing
// (e.g. options.Env = map[string]string{...}). The provided function must be thread safe.
func (specs ExtensionTestSpecs) AddBeforeSpawn(fn func(name string, options *SpawnOptions)) {
	task := &BeforeSpawnTask{fn: fn}
	specs.Walk(func(spec *ExtensionTestSpec) {
		spec.beforeSpawn = append(spec.beforeSpawn, task)
	})
}

// AddBeforeEach adds a function that runs before each test starts executing. The ExtensionTestSpec is
// passed in for contextual information, but must not be modified. Env is cloned before the callback
// so map mutations cannot affect the environment passed to RunParallel. The provided function must
// be thread safe.
func (specs ExtensionTestSpecs) AddBeforeEach(fn func(spec ExtensionTestSpec)) {
	task := &SpecTask{fn: fn}
	specs.Walk(func(spec *ExtensionTestSpec) {
		spec.beforeEach = append(spec.beforeEach, task)
	})
}

// AddAfterEach adds a function that runs after each test has finished executing. The ExtensionTestResult
// can be modified if needed. The provided function must be thread safe.
func (specs ExtensionTestSpecs) AddAfterEach(fn func(task *ExtensionTestResult)) {
	task := &TestResultTask{fn: fn}
	specs.Walk(func(spec *ExtensionTestSpec) {
		spec.afterEach = append(spec.afterEach, task)
	})
}

// MustFilter filters specs using the given celExprs.  Each celExpr is OR'd together, if any
// match the spec is included in the filtered set. If your CEL expression is invalid or filtering
// otherwise fails, this function panics.
func (specs ExtensionTestSpecs) MustFilter(celExprs []string) ExtensionTestSpecs {
	specs, err := specs.Filter(celExprs)
	if err != nil {
		panic(fmt.Sprintf("filter did not succeed: %s", err.Error()))
	}

	return specs
}

// Filter filters specs using the given celExprs.  Each celExpr is OR'd together, if any
// match the spec is included in the filtered set.
func (specs ExtensionTestSpecs) Filter(celExprs []string) (ExtensionTestSpecs, error) {
	var filteredSpecs ExtensionTestSpecs

	// Empty filters returns all
	if len(celExprs) == 0 {
		return specs, nil
	}

	env, err := cel.NewEnv(
		cel.Declarations(
			decls.NewVar("source", decls.String),
			decls.NewVar("name", decls.String),
			decls.NewVar("originalName", decls.String),
			decls.NewVar("labels", decls.NewListType(decls.String)),
			decls.NewVar("codeLocations", decls.NewListType(decls.String)),
			decls.NewVar("tags", decls.NewMapType(decls.String, decls.String)),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create CEL environment: %w", err)
	}

	// OR all expressions together
	for _, spec := range specs {
		include := false
		for _, celExpr := range celExprs {
			prg, err := programForCEL(env, celExpr)
			if err != nil {
				return nil, err
			}
			out, _, err := prg.Eval(map[string]interface{}{
				"name":          spec.Name,
				"source":        spec.Source,
				"originalName":  spec.OriginalName,
				"labels":        spec.Labels.UnsortedList(),
				"codeLocations": spec.CodeLocations,
				"tags":          spec.Tags,
			})
			if err != nil {
				return nil, fmt.Errorf("error evaluating CEL expression: %v", err)
			}

			// If any CEL expression evaluates to true, include the TestSpec
			if out == types.True {
				include = true
				break
			}
		}
		if include {
			filteredSpecs = append(filteredSpecs, spec)
		}
	}

	return filteredSpecs, nil
}

func programForCEL(env *cel.Env, celExpr string) (cel.Program, error) {
	// Parse CEL expression
	ast, iss := env.Parse(celExpr)
	if iss.Err() != nil {
		return nil, fmt.Errorf("error parsing CEL expression '%s': %v", celExpr, iss.Err())
	}

	// Check the AST
	checked, iss := env.Check(ast)
	if iss.Err() != nil {
		return nil, fmt.Errorf("error checking CEL expression '%s': %v", celExpr, iss.Err())
	}

	// Create a CEL program from the checked AST
	prg, err := env.Program(checked)
	if err != nil {
		return nil, fmt.Errorf("error creating CEL program: %v", err)
	}
	return prg, nil
}

// FilterByEnvironment checks both the Include and Exclude fields of the ExtensionTestSpec to return those specs which match.
// Tests will be included by default unless they are explicitly excluded. If Include is specified, only those tests matching
// the CEL expression will be included.
//
// See helper functions in extensiontests/environment.go to craft CEL expressions
func (specs ExtensionTestSpecs) FilterByEnvironment(envFlags flags.EnvironmentalFlags) (ExtensionTestSpecs, error) {
	var filteredSpecs ExtensionTestSpecs
	if envFlags.IsEmpty() {
		return specs, nil
	}

	env, err := cel.NewEnv(
		cel.Declarations(
			decls.NewVar("apiGroups", decls.NewListType(decls.String)),
			decls.NewVar("architecture", decls.String),
			decls.NewVar("externalConnectivity", decls.String),
			decls.NewVar("fact_keys", decls.NewListType(decls.String)),
			decls.NewVar("facts", decls.NewMapType(decls.String, decls.String)),
			decls.NewVar("featureGates", decls.NewListType(decls.String)),
			decls.NewVar("network", decls.String),
			decls.NewVar("networkStack", decls.String),
			decls.NewVar("optionalCapabilities", decls.NewListType(decls.String)),
			decls.NewVar("platform", decls.String),
			decls.NewVar("topology", decls.String),
			decls.NewVar("upgrade", decls.String),
			decls.NewVar("version", decls.String),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create CEL environment: %w", err)
	}
	factKeys := make([]string, len(envFlags.Facts))
	for k := range envFlags.Facts {
		factKeys = append(factKeys, k)
	}
	vars := map[string]interface{}{
		"apiGroups":            envFlags.APIGroups,
		"architecture":         envFlags.Architecture,
		"externalConnectivity": envFlags.ExternalConnectivity,
		"fact_keys":            factKeys,
		"facts":                envFlags.Facts,
		"featureGates":         envFlags.FeatureGates,
		"network":              envFlags.Network,
		"networkStack":         envFlags.NetworkStack,
		"optionalCapabilities": envFlags.OptionalCapabilities,
		"platform":             envFlags.Platform,
		"topology":             envFlags.Topology,
		"upgrade":              envFlags.Upgrade,
		"version":              envFlags.Version,
	}

	for _, spec := range specs {
		envSel := spec.EnvironmentSelector
		// If there is no include or exclude CEL, include it implicitly
		if envSel.IsEmpty() {
			filteredSpecs = append(filteredSpecs, spec)
			continue
		}

		if envSel.Exclude != "" {
			prg, err := programForCEL(env, envSel.Exclude)
			if err != nil {
				return nil, err
			}
			out, _, err := prg.Eval(vars)
			if err != nil {
				return nil, fmt.Errorf("error evaluating CEL expression: %v", err)
			}
			// If it is explicitly excluded, don't check include
			if out == types.True {
				continue
			}
		}

		if envSel.Include != "" {
			prg, err := programForCEL(env, envSel.Include)
			if err != nil {
				return nil, err
			}
			out, _, err := prg.Eval(vars)
			if err != nil {
				return nil, fmt.Errorf("error evaluating CEL expression: %v", err)
			}

			if out == types.True {
				filteredSpecs = append(filteredSpecs, spec)
			}
		} else { // If it hasn't been excluded, and there is no "include" it will be implicitly included
			filteredSpecs = append(filteredSpecs, spec)
		}

	}

	return filteredSpecs, nil
}

// AddLabel adds the labels to each spec.
func (specs ExtensionTestSpecs) AddLabel(labels ...string) ExtensionTestSpecs {
	for i := range specs {
		specs[i].Labels.Insert(labels...)
	}

	return specs
}

// RemoveLabel removes the labels from each spec.
func (specs ExtensionTestSpecs) RemoveLabel(labels ...string) ExtensionTestSpecs {
	for i := range specs {
		specs[i].Labels.Delete(labels...)
	}

	return specs
}

// SetTag specifies a key/value pair for each spec.
func (specs ExtensionTestSpecs) SetTag(key, value string) ExtensionTestSpecs {
	for i := range specs {
		specs[i].Tags[key] = value
	}

	return specs
}

// UnsetTag removes the specified key from each spec.
func (specs ExtensionTestSpecs) UnsetTag(key string) ExtensionTestSpecs {
	for i := range specs {
		delete(specs[i].Tags, key)
	}

	return specs
}

// Include adds the specified CEL expression to explicitly include tests by environment to each spec
func (specs ExtensionTestSpecs) Include(includeCEL string) ExtensionTestSpecs {
	for _, spec := range specs {
		spec.Include(includeCEL)
	}
	return specs
}

// Exclude adds the specified CEL expression to explicitly exclude tests by environment to each spec
func (specs ExtensionTestSpecs) Exclude(excludeCEL string) ExtensionTestSpecs {
	for _, spec := range specs {
		spec.Exclude(excludeCEL)
	}
	return specs
}

// Include adds the specified CEL expression to explicitly include tests by environment.
// If there is already an "include" defined, it will OR the expressions together
func (spec *ExtensionTestSpec) Include(includeCEL string) *ExtensionTestSpec {
	existingInclude := spec.EnvironmentSelector.Include
	if existingInclude != "" {
		includeCEL = fmt.Sprintf("(%s) || (%s)", existingInclude, includeCEL)
	}

	spec.EnvironmentSelector.Include = includeCEL
	return spec
}

// Exclude adds the specified CEL expression to explicitly exclude tests by environment.
// If there is already an "exclude" defined, it will OR the expressions together
func (spec *ExtensionTestSpec) Exclude(excludeCEL string) *ExtensionTestSpec {
	existingExclude := spec.EnvironmentSelector.Exclude
	if existingExclude != "" {
		excludeCEL = fmt.Sprintf("(%s) || (%s)", existingExclude, excludeCEL)
	}

	spec.EnvironmentSelector.Exclude = excludeCEL
	return spec
}

func runSpec(ctx context.Context, spec *ExtensionTestSpec, runSingleSpec bool) *ExtensionTestResult {
	startTime := time.Now().UTC()
	var res *ExtensionTestResult
	if runSingleSpec || spec.RunParallel == nil {
		res = spec.Run(ctx)
	} else {
		res = spec.RunParallel(ctx)
	}
	duration := time.Since(startTime)
	endTime := startTime.Add(duration).UTC()
	if res == nil {
		// this shouldn't happen
		panic(fmt.Sprintf("test produced no result: %s", spec.Name))
	}

	finalizeResult(res, spec, startTime, endTime)
	return res
}

// finalizeResult sets the lifecycle, fills in the timing the runner did not populate, and normalizes the
// result type.
func finalizeResult(res *ExtensionTestResult, spec *ExtensionTestSpec, startTime, endTime time.Time) {
	res.Lifecycle = spec.Lifecycle

	// If the runner doesn't populate this info, we should set it
	if res.StartTime == nil {
		res.StartTime = dbtime.Ptr(startTime)
	}
	if res.EndTime == nil {
		res.EndTime = dbtime.Ptr(endTime)
	}
	// Derive the duration from this result's own timestamps, not the caller's window: for ordered groups
	// that window covers every member.
	if res.Duration == 0 {
		res.Duration = time.Time(*res.EndTime).Sub(time.Time(*res.StartTime)).Milliseconds()
	}

	// Normalize unknown result types to ResultFailed so the scheduler's failure
	// counting and the process exit code stay consistent with JUnit output.
	// An unknown result (e.g. empty string) would otherwise cause run-suite to
	// exit 0 while JUnit reports a failure.
	switch res.Result {
	case ResultPassed, ResultFailed, ResultSkipped:
		// valid
	default:
		if res.Error == "" {
			res.Error = fmt.Sprintf("test produced unknown result type %q; normalized to failed", res.Result)
		}
		res.Result = ResultFailed
	}
}

// runOrderedGroup runs the members with a single group.Run call. BeforeEach hooks run for every member
// first, AfterEach hooks for every member once the group has finished. A member without a result is
// reported as failed. Like the scheduler, it doesn't start anything once ctx is canceled.
func runOrderedGroup(ctx context.Context, group *OrderedGroup, members ExtensionTestSpecs, recorder *resultRecorder) {
	if ctx.Err() != nil {
		return
	}

	for _, spec := range members {
		runBeforeEach(spec)
	}

	startTime := time.Now().UTC()
	results := group.Run(ctx, members)
	endTime := time.Now().UTC()

	for i, spec := range members {
		var res *ExtensionTestResult
		if i < len(results) {
			res = results[i]
		}
		if res == nil {
			res = &ExtensionTestResult{
				Result: ResultFailed,
				Error:  fmt.Sprintf("ordered group %q produced no result for test %q", group.Name, spec.Name),
			}
		}
		// Report under the member's name, also to AfterEach, including for the failures synthesized here.
		res.Name = spec.Name
		finalizeResult(res, spec, startTime, endTime)
		runAfterEach(spec, res)
		recorder.record(spec, res)
	}
}

// runBeforeAll runs the BeforeAll hooks of all specs.
func (specs ExtensionTestSpecs) runBeforeAll() {
	for _, spec := range specs {
		for _, beforeAllTask := range spec.beforeAll {
			beforeAllTask.Run()
		}
	}
}

// runAfterAll runs the AfterAll hooks of all specs.
func (specs ExtensionTestSpecs) runAfterAll() {
	for _, spec := range specs {
		for _, afterAllTask := range spec.afterAll {
			afterAllTask.Run()
		}
	}
}

// runBeforeSpawn runs the BeforeSpawn hooks of a spec and applies the spawn options they set.
func runBeforeSpawn(spec *ExtensionTestSpec) {
	options := &SpawnOptions{
		Env:     maps.Clone(spec.Env),
		Timeout: spec.Timeout,
	}
	for _, beforeSpawnTask := range spec.beforeSpawn {
		beforeSpawnTask.Run(spec.Name, options)
	}
	spec.Env = maps.Clone(options.Env)
	spec.Timeout = options.Timeout
}

// runBeforeEach runs the BeforeEach hooks of a spec.
func runBeforeEach(spec *ExtensionTestSpec) {
	for _, beforeEachTask := range spec.beforeEach {
		// Clone Env so BeforeEach cannot mutate the map that RunParallel later passes to
		// the child. Other fields stay a shallow copy.
		snapshot := *spec
		snapshot.Env = maps.Clone(spec.Env)
		beforeEachTask.Run(snapshot)
	}
}

// runAfterEach runs the AfterEach hooks of a spec with its result.
func runAfterEach(spec *ExtensionTestSpec, res *ExtensionTestResult) {
	for _, afterEachTask := range spec.afterEach {
		afterEachTask.Run(res)
	}
}
