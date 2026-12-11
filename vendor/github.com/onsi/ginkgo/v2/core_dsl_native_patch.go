package ginkgo

import (
	"fmt"
	"os"
	"time"

	"github.com/onsi/ginkgo/v2/internal"
	"github.com/onsi/ginkgo/v2/internal/global"
	"github.com/onsi/ginkgo/v2/internal/interrupt_handler"
	"github.com/onsi/ginkgo/v2/internal/parallel_support"
	"github.com/onsi/ginkgo/v2/reporters"
	"github.com/onsi/ginkgo/v2/types"
)

// ParallelServer is Ginkgo's parallel coordination server, normally hosted by the ginkgo CLI.
// Exposed so that an orchestrator binary can host it and spawn its own worker processes.
type ParallelServer = parallel_support.Server

// NewParallelServer creates (but does not start) a parallel server for parallelTotal worker
// processes. All spec reports from all workers are delivered to reporter.
func NewParallelServer(parallelTotal int, reporter reporters.Reporter) (ParallelServer, error) {
	return parallel_support.NewServer(parallelTotal, reporter)
}

// SubsetRunOptions configures RunSpecsSubset.
type SubsetRunOptions struct {
	// Reporter receives spec reports when running with ParallelTotal == 1. When running in
	// parallel, reports go to the reporter attached to the ParallelServer instead.
	Reporter reporters.Reporter
	// AroundNodes wrap every node of every spec.
	AroundNodes types.AroundNodes
	// TimeoutFor returns a default SpecTimeout for specs that do not declare one.
	TimeoutFor func(types.TestSpec) time.Duration
}

// RunSpecsSubset is the equivalent of RunSpecs for a caller-selected list of specs (obtained via
// GetSuite().WalkTests). Unlike GetSuite().RunSpec it runs all of them in one invocation of Ginkgo's
// engine so Ordered containers, BeforeAll/AfterAll, Serial and FlakeAttempts behave natively.
//
// If suiteConfig.ParallelTotal > 1 this process acts as worker ParallelProcess and connects to the
// ParallelServer at suiteConfig.ParallelHost.
func RunSpecsSubset(specs []types.TestSpec, suiteConfig types.SuiteConfig, opts SubsetRunOptions) (bool, error) {
	if global.SuiteDidRun {
		return false, types.GinkgoErrors.RerunningSuite()
	}
	global.SuiteDidRun = true

	if !global.Suite.InPhaseBuildTree() {
		if err := global.Suite.BuildTree(); err != nil {
			return false, err
		}
	}

	reporter := opts.Reporter
	if reporter == nil {
		reporter = reporters.NoopReporter{}
	}
	var client parallel_support.Client
	if suiteConfig.ParallelTotal > 1 {
		reporter = reporters.NoopReporter{}
		client = parallel_support.NewClient(suiteConfig.ParallelHost)
		if !client.Connect() {
			return false, types.GinkgoErrors.UnreachableParallelHost(suiteConfig.ParallelHost)
		}
		defer client.Close()
	}

	// Always capture per-spec stdout/stderr into the spec report; callers own stdout for results.
	interceptor := internal.NewOutputInterceptor()
	defer interceptor.Shutdown()

	writer, ok := GinkgoWriter.(*internal.Writer)
	if !ok {
		return false, fmt.Errorf("GinkgoWriter has been replaced with an unsupported type %T", GinkgoWriter)
	}
	writer.SetMode(internal.WriterModeBufferOnly)

	suitePath, err := os.Getwd()
	if err != nil {
		return false, err
	}

	passed := global.Suite.RunSpecsSubset(specs, "", suitePath, global.Failer, reporter, writer, interceptor,
		interrupt_handler.NewInterruptHandler(client), client, suiteConfig, opts.AroundNodes, opts.TimeoutFor)
	return passed, nil
}
