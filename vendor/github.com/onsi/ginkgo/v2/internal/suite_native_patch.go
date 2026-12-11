package internal

import (
	"time"

	"github.com/onsi/ginkgo/v2/internal/interrupt_handler"
	"github.com/onsi/ginkgo/v2/internal/parallel_support"
	"github.com/onsi/ginkgo/v2/reporters"
	"github.com/onsi/ginkgo/v2/types"
)

// RunSpecsSubset runs an explicit, caller-selected list of specs through Ginkgo's normal
// execution engine (runSpecs), rather than one spec at a time. This preserves native Ginkgo
// semantics that per-spec execution breaks: Ordered containers, BeforeAll/AfterAll,
// ContinueOnFailure, Serial specs and FlakeAttempts/MustPassRepeatedly. When client is non-nil
// the specs are distributed across processes using Ginkgo's own parallel protocol.
//
// Every participating process must pass the same specs in the same order with the same
// RandomSeed, exactly as Ginkgo requires for a normal parallel run.
//
// timeoutFor, if non-nil, supplies a SpecTimeout for specs that do not declare one. This replaces
// the "kill the process" per-test timeout used when every test ran in its own process.
func (suite *Suite) RunSpecsSubset(specs []types.TestSpec, description string, suitePath string, failer *Failer, reporter reporters.Reporter, writer WriterInterface, outputInterceptor OutputInterceptor, interruptHandler interrupt_handler.InterruptHandlerInterface, client parallel_support.Client, suiteConfig types.SuiteConfig, aroundNodes types.AroundNodes, timeoutFor func(types.TestSpec) time.Duration) bool {
	if suite.phase != PhaseBuildTree {
		panic("cannot run before building the tree = call suite.BuildTree() first")
	}

	internalSpecs := make(Specs, 0, len(specs))
	for _, s := range specs {
		spec := s.(Spec)
		if timeoutFor != nil && spec.SpecTimeout() == 0 {
			if timeout := timeoutFor(s); timeout > 0 {
				// copy so we never mutate nodes shared with other generated specs
				spec.Nodes = append(Nodes{}, spec.Nodes...)
				for i := range spec.Nodes {
					if spec.Nodes[i].NodeType.Is(types.NodeTypeIt) {
						spec.Nodes[i].SpecTimeout = timeout
					}
				}
			}
		}
		internalSpecs = append(internalSpecs, spec)
	}
	internalSpecs = ComputeAroundNodes(internalSpecs)

	suite.phase = PhaseRun
	suite.client = client
	suite.failer = failer
	suite.reporter = reporter
	suite.writer = writer
	suite.outputInterceptor = outputInterceptor
	suite.interruptHandler = interruptHandler
	suite.config = suiteConfig
	suite.aroundNodes = aroundNodes
	if suite.config.Timeout > 0 {
		suite.deadline = time.Now().Add(suite.config.Timeout)
	}

	cancelProgressHandler := RegisterForProgressSignal(suite.handleProgressSignal)
	defer cancelProgressHandler()

	return suite.runSpecs(description, Labels{}, SemVerConstraints{}, ComponentSemVerConstraints{}, suitePath, false, internalSpecs)
}
