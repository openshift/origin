package extensiontests

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/checker/decls"
	"github.com/google/cel-go/common/types"

	"github.com/openshift-eng/openshift-tests-extension/pkg/dbtime"
	"github.com/openshift-eng/openshift-tests-extension/pkg/execution"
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
// Run is the controller role. It plans the selection into units: the selected members of a group
// (two or more specs sharing a Group) form one unit, every other spec is a unit of its own. A multi-member
// unit is dispatched to one child process (`run-test --require-group`) even when it is the whole selection.
// A selection of one spec runs it in-process, and so do singleton units' fallbacks when RunParallel is nil.
//
// Tests are scheduled using isolation-aware scheduling that respects conflicts, taints, and
// tolerations defined in each spec's Resources.Isolation field. A unit reserves the merged requirements
// of its members.
func (specs ExtensionTestSpecs) Run(ctx context.Context, w ResultWriter, maxConcurrent int, opts ...SchedulerOption) ([]*ExtensionTestResult, error) {
	// If we have only a single spec to run, we do that differently than running multiple.
	// Multiple specs can run in parallel and do so by exec-ing back into the binary with `run-test`
	// with a single test to execute. This means that to avoid infinite recursion, when requesting a
	// single test to run we need to run it in process.
	if maxConcurrent < 1 {
		return nil, fmt.Errorf("max concurrency must be positive, got %d", maxConcurrent)
	}
	runSingleSpec := len(specs) == 1

	// Create scheduler before BeforeAll hooks so validation errors don't leave
	// setup side effects without cleanup.
	scheduler, err := newScheduler(specs, true, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create scheduler: %w", err)
	}
	return specs.execute(w, func(recorder *resultRecorder) {
		runScheduled(ctx, scheduler, maxConcurrent, runSingleSpec, recorder)
	})
}

// SharedGroup returns the group when there are at least two specs and all of them are members of the
// same runnable group. Otherwise it returns nil.
func (specs ExtensionTestSpecs) SharedGroup() *Group {
	if len(specs) < 2 {
		return nil
	}
	group := specs[0].groupOrNil()
	if !group.Runnable() {
		return nil
	}
	for _, spec := range specs {
		if spec.groupOrNil() != group {
			return nil
		}
	}
	return group
}

func (s *ExtensionTestSpec) groupOrNil() *Group {
	if s == nil {
		return nil
	}
	return s.Group
}

// RequireGroup validates a dispatched group request (`run-test --require-group`). The specs must be two
// or more distinct members of one runnable group.
func (specs ExtensionTestSpecs) RequireGroup() (*Group, error) {
	if len(specs) < 2 {
		return nil, fmt.Errorf("a group needs at least two tests, got %d", len(specs))
	}
	if err := validateSpecs(specs); err != nil {
		return nil, err
	}
	first := specs[0].Group
	if first == nil {
		return nil, fmt.Errorf("test %q is not a member of a group", specs[0].Name)
	}
	names := make(map[string]bool, len(specs))
	for _, spec := range specs {
		if spec.Source != specs[0].Source {
			return nil, fmt.Errorf("group %q spans components %q and %q", first.Name, specs[0].Source, spec.Source)
		}
		if names[spec.Name] {
			return nil, fmt.Errorf("group %q repeats name %q", first.Name, spec.Name)
		}
		names[spec.Name] = true
		if spec.Group != first {
			return nil, fmt.Errorf("tests %q and %q are not members of the same group", specs[0].Name, spec.Name)
		}
	}
	if !first.Runnable() {
		return nil, fmt.Errorf("group %q has no runner in this binary", first.Name)
	}
	return first, nil
}

// RunGroup runs the specs, which must all be members of one runnable group (see SharedGroup), together in
// this process with a single call of the group's runner, so state shared by the group is set up once. It is
// the child role: it never spawns. BeforeAll and AfterAll run once, BeforeEach for every member before the
// group starts, and AfterEach for every member after it has finished. BeforeSpawn doesn't run. A member
// without a result is reported as failed. Returns an error if any test spec failed, like Run.
func (specs ExtensionTestSpecs) RunGroup(ctx context.Context, w ResultWriter) ([]*ExtensionTestResult, error) {
	group, err := specs.RequireGroup()
	if err != nil {
		return nil, err
	}
	// Validated before BeforeAll hooks, like Run, so errors don't leave setup side effects without cleanup.
	return specs.execute(w, func(recorder *resultRecorder) {
		runGroupInProcess(ctx, group, specs, recorder)
	})
}

// execute runs the steps shared by Run and RunGroup around run: BeforeAll, AfterAll and the
// result summary. The specs must have been validated.
func (specs ExtensionTestSpecs) execute(w ResultWriter, run func(*resultRecorder)) ([]*ExtensionTestResult, error) {
	recorder := newResultRecorder(w, len(specs))
	specs.runBeforeAll()
	// AfterAll also runs when run panics on the calling goroutine.
	defer specs.runAfterAll()
	run(recorder)
	return recorder.finish()
}

// runScheduled runs the units handed out by the scheduler on maxConcurrent workers and returns once all
// of them have completed or ctx is cancelled.
func runScheduled(ctx context.Context, scheduler *testScheduler, maxConcurrent int, runSingleSpec bool, recorder *resultRecorder) {
	execution.Run(ctx, execution.Scheduler[*ExtensionTestSpec](scheduler.units), maxConcurrent,
		func(ctx context.Context, unit *execution.Unit[*ExtensionTestSpec]) {
			if len(unit.Members) > 1 {
				runGroupUnit(ctx, unit.Members, recorder)
				return
			}
			runSingleton(ctx, unit.Members[0], runSingleSpec, recorder)
		})
}

func runSingleton(ctx context.Context, spec *ExtensionTestSpec, runSingleSpec bool, recorder *resultRecorder) {
	// BeforeSpawn runs only when this invocation will use RunParallel.
	// Single-spec run-test children execute Run in-process and skip it,
	// even when a custom parent runner does not set SpawnedChildEnv.
	willRunParallel := !runSingleSpec && spec.RunParallel != nil
	if willRunParallel && os.Getenv(SpawnedChildEnv) != "1" {
		runBeforeSpawn(spec)
	}

	runBeforeEach(spec)
	res := runSpec(ctx, spec, runSingleSpec)
	recorder.count(res)
	runAfterEach(spec, res)
	recorder.publish(spec, res)
}

// spawnGroup starts the child process for a multi-member unit. It is a variable so tests can run without
// re-executing the test binary.
var spawnGroup = spawnProcessToRunGroup

// runGroupUnit dispatches the members of a unit to one child process and publishes one result per member.
func runGroupUnit(ctx context.Context, members ExtensionTestSpecs, recorder *resultRecorder) {
	// Spawn hooks run in the parent only, like for singletons, and before the members' BeforeEach.
	if os.Getenv(SpawnedChildEnv) != "1" {
		for _, spec := range members {
			runBeforeSpawn(spec)
		}
	}
	for _, spec := range members {
		runBeforeEach(spec)
	}

	// Collected after the spawn hooks, because they can override both.
	env, envErr := mergeMemberEnv(members)
	timeout := groupTimeout(members)

	start := time.Now().UTC()
	var results []*ExtensionTestResult
	if envErr == nil {
		results = spawnGroup(ctx, members, timeout, env)
	}
	end := time.Now().UTC()

	for i, spec := range members {
		var res *ExtensionTestResult
		switch {
		case envErr != nil:
			res = &ExtensionTestResult{Result: ResultFailed, Error: envErr.Error()}
		case i < len(results):
			res = results[i]
		}
		recorder.finishGroupMember(spec, res, start, end)
	}
}

// groupTimeout is the budget of a group child: the members run one after another, so their effective
// timeouts add up. A member without a timeout gets the spawn default.
func groupTimeout(members ExtensionTestSpecs) time.Duration {
	var total time.Duration
	for _, spec := range members {
		if spec.Timeout > 0 {
			total += spec.Timeout
		} else {
			total += DefaultSpawnTimeout
		}
	}
	return total
}

// mergeMemberEnv merges the environments of the members. A key set to different values by members fails
// the whole unit: the child is one process and can't have both.
func mergeMemberEnv(members ExtensionTestSpecs) (map[string]string, error) {
	merged := map[string]string{}
	owners := map[string][]string{}
	conflicting := map[string]struct{}{}
	for _, spec := range members {
		for k, v := range spec.Env {
			if cur, ok := merged[k]; ok && cur != v {
				conflicting[k] = struct{}{}
			}
			merged[k] = v
			owners[k] = append(owners[k], spec.Name)
		}
	}
	if len(conflicting) == 0 {
		return merged, nil
	}
	var problems []string
	for _, k := range slices.Sorted(maps.Keys(conflicting)) {
		problems = append(problems, fmt.Sprintf("%q (set by: %s)", k, strings.Join(owners[k], ", ")))
	}
	return nil, fmt.Errorf("members of a group set conflicting values for environment variables %s; the group was not run",
		strings.Join(problems, "; "))
}

// resultRecorder collects the results of one Run invocation: it writes each result as it completes,
// and counts failures by lifecycle. Its methods are safe for concurrent use.
type resultRecorder struct {
	w                   ResultWriter
	results             chan *ExtensionTestResult
	terminalFailures    atomic.Int64
	nonTerminalFailures atomic.Int64
}

func newResultRecorder(w ResultWriter, capacity int) *resultRecorder {
	return &resultRecorder{w: w, results: make(chan *ExtensionTestResult, capacity)}
}

// count adds the result to the failure counts by lifecycle.
func (r *resultRecorder) count(res *ExtensionTestResult) {
	if res.Result == ResultFailed {
		if res.Lifecycle.IsTerminal() {
			r.terminalFailures.Add(1)
		} else {
			r.nonTerminalFailures.Add(1)
		}
	}
}

// publish writes the result under the registered name of the spec. We can't assume the runner will set the
// name of a test; it may not know it. Even if it does, we may want to modify it (e.g. k8s-tests for
// annotations currently).
func (r *resultRecorder) publish(spec *ExtensionTestSpec, res *ExtensionTestResult) {
	res.Name = spec.Name
	r.w.Write(res)
	r.results <- res
}

// finishGroupMember completes the result of a group member: a missing result becomes a failure, the
// lifecycle and timestamps are finalised, failures are counted before the AfterEach hooks can change the
// result, and the result is published. Timestamps the runner set are kept.
func (r *resultRecorder) finishGroupMember(spec *ExtensionTestSpec, res *ExtensionTestResult, start, end time.Time) {
	if res == nil {
		res = &ExtensionTestResult{
			Result: ResultFailed,
			Error:  fmt.Sprintf("group %q produced no result for test %q", spec.groupName(), spec.Name),
		}
	}
	// Report under the member's name, also to AfterEach, including for the failures created here.
	res.Name = spec.Name
	finalizeResult(res, spec, start, end)
	if res.Duration == 0 {
		res.Duration = time.Time(*res.EndTime).Sub(time.Time(*res.StartTime)).Milliseconds()
	}
	// Both parents derive suite status from these records. Hooks can enrich the
	// diagnostics, but the runner owns the member's outcome and lifecycle.
	outcome := res.Result
	r.count(res)
	runAfterEach(spec, res)
	res.Result, res.Lifecycle = outcome, spec.Lifecycle
	r.publish(spec, res)
}

func (s *ExtensionTestSpec) groupName() string {
	if s.Group == nil {
		return ""
	}
	return s.Group.Name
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
	if res.Duration == 0 {
		res.Duration = duration.Milliseconds()
	}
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

// runGroupInProcess runs the members with a single group runner call. BeforeEach hooks run for every member
// first, AfterEach hooks for every member once the group has finished. Like the scheduler, it doesn't start
// anything once ctx is canceled.
func runGroupInProcess(ctx context.Context, group *Group, members ExtensionTestSpecs, recorder *resultRecorder) {
	if ctx.Err() != nil {
		return
	}

	for _, spec := range members {
		runBeforeEach(spec)
	}

	startTime := time.Now().UTC()
	results := group.run(ctx, members)
	endTime := time.Now().UTC()

	for i, spec := range members {
		var res *ExtensionTestResult
		if i < len(results) {
			res = results[i]
		}
		recorder.finishGroupMember(spec, res, startTime, endTime)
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
