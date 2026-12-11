package extensiontests

import (
	"context"
	"time"

	"github.com/openshift-eng/openshift-tests-extension/pkg/dbtime"
	"github.com/openshift-eng/openshift-tests-extension/pkg/util/sets"
)

type Lifecycle string

var LifecycleInforming Lifecycle = "informing"
var LifecycleBlocking Lifecycle = "blocking"

// SpawnedChildEnv is set to "1" on processes created by SpawnProcessToRunTest.
// Custom RunParallel implementations that start a child process which may execute
// multiple specs must also set it so BeforeSpawn runs only in the parent.
const SpawnedChildEnv = "OTE_SPAWNED_CHILD"

// IsTerminal returns true if failures in tests with this lifecycle should cause
// the test run to exit with a non-zero exit code.
func (l Lifecycle) IsTerminal() bool {
	return l != LifecycleInforming
}

type ExtensionTestSpecs []*ExtensionTestSpec

// SpawnOptions contains the per-dispatch settings a BeforeSpawn hook may change.
type SpawnOptions struct {
	Env     map[string]string
	Timeout time.Duration
}

type ExtensionTestSpec struct {
	Name string `json:"name"`

	// OriginalName contains the very first name this test was ever known as, used to preserve
	// history across all names.
	OriginalName string `json:"originalName,omitempty"`

	// Labels are single string values to apply to the test spec
	Labels sets.Set[string] `json:"labels"`

	// Tags are key:value pairs
	Tags map[string]string `json:"tags,omitempty"`

	// Resources gives optional information about what's required to run this test.
	Resources Resources `json:"resources"`

	// Source is the origin of the test.
	Source string `json:"source"`

	// CodeLocations are the files where the spec originates from.
	CodeLocations []string `json:"codeLocations,omitempty"`

	// Lifecycle informs the executor whether the test is informing only, and should not cause the
	// overall job run to fail, or if it's blocking where a failure of the test is fatal.
	// Informing lifecycle tests can be used temporarily to gather information about a test's stability.
	// Tests must not remain informing forever.
	Lifecycle Lifecycle `json:"lifecycle"`

	// EnvironmentSelector allows for CEL expressions to be used to control test inclusion
	EnvironmentSelector EnvironmentSelector `json:"environmentSelector,omitempty"`

	// Run invokes a test in-process.  It must not call back into `ote-binary run-test` because that will usually
	// cause an infinite recursion.
	Run func(ctx context.Context) *ExtensionTestResult `json:"-"`

	// RunParallel invokes a test in parallel with other tests. This is usually done by exec-ing out
	// to the `ote-binary run-test "test name"` command and interpreting the result. Custom runners
	// that start a child process which may execute multiple specs must set SpawnedChildEnv to "1"
	// in the child's environment.
	RunParallel func(ctx context.Context) *ExtensionTestResult `json:"-"`

	// Group is set when the spec belongs to a group that must run as one unit, for example the specs of a
	// Ginkgo container decorated with OrderedGroup. Specs that share a Group pointer are dispatched to one
	// child process together. The runnable part is process-local: it comes from the registration, not
	// from JSON.
	Group *Group `json:"group,omitempty"`

	// Timeout is the maximum duration for this test. If set, it overrides the default 90-minute
	// timeout used by SpawnProcessToRunTest. This is typically populated from Suite.TestTimeout.
	Timeout time.Duration `json:"-"`

	// Env holds extra environment variables for the RunParallel path; it has no
	// effect on in-process Run. Populate via BeforeSpawn. Ginkgo-generated runners
	// merge it into the child process; custom runners must consume it themselves.
	Env map[string]string `json:"-"`

	// Hook functions
	afterAll    []*OneTimeTask
	beforeAll   []*OneTimeTask
	afterEach   []*TestResultTask
	beforeEach  []*SpecTask
	beforeSpawn []*BeforeSpawnTask
}

// GroupRunner runs the given members of a group in-process, in one run, in the framework's own order. It
// returns results index-aligned with members; a nil entry means the runner produced no report for that
// member. It must not call back into `run-test`.
type GroupRunner func(ctx context.Context, members ExtensionTestSpecs) []*ExtensionTestResult

// Group identifies a set of specs that are dispatched and run together. All members of a group share one
// *Group value.
type Group struct {
	// ID identifies the group. It is opaque and only unique within one listing of one binary: never
	// persist it or compare it across processes, binaries or builds.
	ID string `json:"id"`
	// Name is the display name of the group, for example the full text of the Ginkgo container. Parents
	// use it as a deterministic sharding input.
	Name string `json:"name"`
	// Kind describes the runner, for diagnostics. Ginkgo ordered containers use "ordered".
	Kind string `json:"kind"`

	run GroupRunner
}

// NewGroup creates the group shared by the members of one unit. run is the process-local runner; a group
// decoded from JSON has none and can't run.
func NewGroup(id, name, kind string, run GroupRunner) *Group {
	return &Group{ID: id, Name: name, Kind: kind, run: run}
}

// Runnable reports whether the group has a runner in this process.
func (g *Group) Runnable() bool { return g != nil && g.run != nil }

type Resources struct {
	Isolation     Isolation      `json:"isolation"`
	ResourcePools map[string]int `json:"resourcePools,omitempty"`
	Memory        string         `json:"memory,omitempty"`
	Duration      string         `json:"duration,omitempty"`
	Timeout       string         `json:"timeout,omitempty"`
}

type Isolation struct {
	Mode       string   `json:"mode,omitempty"`
	Conflict   []string `json:"conflict,omitempty"`
	Taint      []string `json:"taint,omitempty"`
	Toleration []string `json:"toleration,omitempty"`
}

type EnvironmentSelector struct {
	Include string `json:"include,omitempty"`
	Exclude string `json:"exclude,omitempty"`
}

func (e EnvironmentSelector) IsEmpty() bool {
	return e.Include == "" && e.Exclude == ""
}

type ExtensionTestResults []*ExtensionTestResult

type Result string

var ResultPassed Result = "passed"
var ResultSkipped Result = "skipped"
var ResultFailed Result = "failed"

type ExtensionTestResult struct {
	Name      string         `json:"name"`
	Lifecycle Lifecycle      `json:"lifecycle"`
	Duration  int64          `json:"duration"`
	StartTime *dbtime.DBTime `json:"startTime"`
	EndTime   *dbtime.DBTime `json:"endTime"`
	Result    Result         `json:"result"`
	Output    string         `json:"output"`
	Error     string         `json:"error,omitempty"`
	Details   []Details      `json:"details,omitempty"`
}

// Details are human-readable messages to further explain skips, timeouts, etc.
// It can also be used to provide contemporaneous information about failures
// that may not be easily returned by must-gather. For larger artifacts (greater than
// 10KB, write them to $EXTENSION_ARTIFACTS_DIR.
type Details struct {
	Name  string      `json:"name"`
	Value interface{} `json:"value"`
}
