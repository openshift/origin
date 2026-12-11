package ginkgo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/reporters"
	"github.com/onsi/ginkgo/v2/types"

	"github.com/openshift-eng/openshift-tests-extension/pkg/dbtime"
	ext "github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
)

// Native execution runs a set of specs through a single invocation of Ginkgo's engine, using Ginkgo's own
// parallel protocol (one coordinating server, N long-lived worker processes) instead of one process per spec.
// This gives specs native Ginkgo semantics: Ordered containers and BeforeAll/AfterAll run once per container,
// Serial specs run alone at the end, FlakeAttempts work, and SynchronizedBeforeSuite could be supported.

type nativeSpec struct {
	spec  types.TestSpec
	order int
}

var (
	nativeSpecsLock sync.Mutex
	nativeSpecs     = map[*ext.ExtensionTestSpec]nativeSpec{}
)

func registerNativeSpec(s *ext.ExtensionTestSpec, spec types.TestSpec) {
	nativeSpecsLock.Lock()
	defer nativeSpecsLock.Unlock()
	nativeSpecs[s] = nativeSpec{spec: spec, order: len(nativeSpecs)}
}

// SupportsNative returns an error if any spec was not built from this process's Ginkgo suite.
func SupportsNative(specs ext.ExtensionTestSpecs) error {
	nativeSpecsLock.Lock()
	defer nativeSpecsLock.Unlock()
	for _, s := range specs {
		if _, ok := nativeSpecs[s]; !ok {
			return fmt.Errorf("spec %q is not a Ginkgo spec and cannot be run natively", s.Name)
		}
	}
	return nil
}

type NativeOptions struct {
	// Component is passed to worker processes so they resolve the same extension.
	Component string
	// Procs is the number of Ginkgo worker processes.
	Procs int
	// Seed must be identical across all processes; it controls spec randomization.
	Seed int64
	// DefaultSpecTimeout applies to specs with no SpecTimeout, ExtensionTestSpec.Timeout or [Timeout:X] in the name.
	DefaultSpecTimeout time.Duration
	// FlakeAttempts maps to Ginkgo's --flake-attempts.
	FlakeAttempts int

	// Worker settings, only set on worker processes.
	WorkerProcess int
	WorkerTotal   int
	WorkerHost    string
}

func specKey(s types.TestSpec) string {
	return s.Text() + "|" + s.LeafCodeLocation().String()
}

func reportKey(r types.SpecReport) string {
	return r.FullText() + "|" + r.LeafNodeLocation.String()
}

// orderNative returns specs in Ginkgo tree order. Every process must use the same order.
func orderNative(specs ext.ExtensionTestSpecs) (ext.ExtensionTestSpecs, map[string]*ext.ExtensionTestSpec, []types.TestSpec, error) {
	if err := SupportsNative(specs); err != nil {
		return nil, nil, nil, err
	}
	nativeSpecsLock.Lock()
	defer nativeSpecsLock.Unlock()

	ordered := append(ext.ExtensionTestSpecs{}, specs...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return nativeSpecs[ordered[i]].order < nativeSpecs[ordered[j]].order
	})
	byKey := map[string]*ext.ExtensionTestSpec{}
	ginkgoSpecs := make([]types.TestSpec, 0, len(ordered))
	for _, s := range ordered {
		gs := nativeSpecs[s].spec
		if _, dup := byKey[specKey(gs)]; dup {
			continue
		}
		byKey[specKey(gs)] = s
		ginkgoSpecs = append(ginkgoSpecs, gs)
	}
	return ordered, byKey, ginkgoSpecs, nil
}

var timeoutInNameRE = regexp.MustCompile(`\[Timeout:([^\]]+)\]`)

func (o NativeOptions) suiteConfig() types.SuiteConfig {
	suiteConfig, _ := ginkgo.GinkgoConfiguration()
	suiteConfig.RandomizeAllSpecs = true
	suiteConfig.RandomSeed = o.Seed
	suiteConfig.Timeout = 24 * time.Hour
	suiteConfig.FlakeAttempts = o.FlakeAttempts
	suiteConfig.ParallelProcess = 1
	suiteConfig.ParallelTotal = 1
	if o.WorkerTotal > 1 {
		suiteConfig.ParallelProcess = o.WorkerProcess
		suiteConfig.ParallelTotal = o.WorkerTotal
		suiteConfig.ParallelHost = o.WorkerHost
	}
	return suiteConfig
}

func runSubset(specs ext.ExtensionTestSpecs, opts NativeOptions, reporter reporters.Reporter) (bool, error) {
	if _, _, err := configureGinkgo(); err != nil {
		return false, err
	}
	_, byKey, ginkgoSpecs, err := orderNative(specs)
	if err != nil {
		return false, err
	}

	// OTE BeforeEach hooks run inside the spec, so a hook calling ginkgo.Fail fails that spec.
	var lastKey string
	beforeEach := ginkgo.AroundNode(func(ctx context.Context, body func(context.Context)) {
		key := reportKey(ginkgo.CurrentSpecReport())
		if key != lastKey {
			lastKey = key
			if s := byKey[key]; s != nil {
				s.RunBeforeEachHooks()
			}
		}
		body(ctx)
	})

	timeoutFor := func(gs types.TestSpec) time.Duration {
		s := byKey[specKey(gs)]
		if s == nil {
			return opts.DefaultSpecTimeout
		}
		if s.Timeout > 0 {
			return s.Timeout
		}
		if m := timeoutInNameRE.FindStringSubmatch(s.Name); m != nil {
			if d, err := time.ParseDuration(m[1]); err == nil {
				return d
			}
		}
		return opts.DefaultSpecTimeout
	}

	specs.RunBeforeAllHooks()
	defer specs.RunAfterAllHooks()

	return ginkgo.RunSpecsSubset(ginkgoSpecs, opts.suiteConfig(), ginkgo.SubsetRunOptions{
		Reporter:    reporter,
		AroundNodes: types.AroundNodes{beforeEach},
		TimeoutFor:  timeoutFor,
	})
}

// RunNativeWorker is the entrypoint for a worker process spawned by RunNative.
func RunNativeWorker(specs ext.ExtensionTestSpecs, opts NativeOptions) error {
	if opts.WorkerTotal < 2 || opts.WorkerHost == "" {
		return fmt.Errorf("worker requires a parallel total > 1 and a host")
	}
	_, err := runSubset(specs, opts, nil)
	return err
}

// RunNative runs specs natively, writing one result per spec to w as each spec completes. Human readable
// progress and worker output go to progress. If Procs > 1 this process hosts Ginkgo's parallel server and
// re-executes os.Args[0] as `run-native` workers.
func RunNative(ctx context.Context, specs ext.ExtensionTestSpecs, opts NativeOptions, w ext.ResultWriter, progress io.Writer) error {
	ordered, byKey, _, err := orderNative(specs)
	if err != nil {
		return err
	}
	if opts.Seed == 0 {
		opts.Seed = time.Now().UnixNano()
	}
	reporter := newResultReporter(byKey, w, progress)

	if opts.Procs <= 1 {
		if _, err := runSubset(ordered, opts, reporter); err != nil {
			return err
		}
		return reporter.finish(ordered)
	}

	server, err := ginkgo.NewParallelServer(opts.Procs, reporter)
	if err != nil {
		return fmt.Errorf("failed to create parallel server: %w", err)
	}
	server.SetOutputDestination(progress)
	server.Start()
	defer server.Close()

	namesFile, err := os.CreateTemp("", "ote-native-names-*")
	if err != nil {
		return err
	}
	defer os.Remove(namesFile.Name())
	for _, s := range ordered {
		fmt.Fprintln(namesFile, s.Name)
	}
	if err := namesFile.Close(); err != nil {
		return err
	}

	var wg sync.WaitGroup
	for proc := 1; proc <= opts.Procs; proc++ {
		args := []string{"run-native",
			"--names-file", namesFile.Name(),
			"--seed", strconv.FormatInt(opts.Seed, 10),
			"--spec-timeout", opts.DefaultSpecTimeout.String(),
			"--flake-attempts", strconv.Itoa(opts.FlakeAttempts),
			"--worker-process", strconv.Itoa(proc),
			"--worker-total", strconv.Itoa(opts.Procs),
			"--worker-host", server.Address(),
		}
		if opts.Component != "" {
			args = append(args, "--component", opts.Component)
		}
		cmd := exec.CommandContext(ctx, os.Args[0], args...)
		// let Ginkgo's interrupt handling run cleanup before we give up on the worker
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGINT) }
		cmd.WaitDelay = 5 * time.Minute
		cmd.Stdout = progress
		cmd.Stderr = progress
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("failed to start worker %d: %w", proc, err)
		}
		var exited atomic.Bool
		server.RegisterAlive(proc, func() bool { return !exited.Load() })
		wg.Add(1)
		go func(proc int) {
			defer wg.Done()
			if err := cmd.Wait(); err != nil {
				fmt.Fprintf(progress, "ginkgo worker %d exited: %v\n", proc, err)
			}
			exited.Store(true)
		}(proc)
	}
	wg.Wait()

	select {
	case <-server.GetSuiteDone():
	case <-time.After(5 * time.Second):
		fmt.Fprintln(progress, "timed out waiting for all ginkgo workers to report back")
	}
	return reporter.finish(ordered)
}

// resultReporter is a Ginkgo reporter that converts spec reports into OTE results.
type resultReporter struct {
	reporters.NoopReporter

	lock     sync.Mutex
	byKey    map[string]*ext.ExtensionTestSpec
	reported map[*ext.ExtensionTestSpec]bool
	w        ext.ResultWriter
	human    reporters.Reporter

	terminalFailures int
}

func newResultReporter(byKey map[string]*ext.ExtensionTestSpec, w ext.ResultWriter, progress io.Writer) *resultReporter {
	return &resultReporter{
		byKey:    byKey,
		reported: map[*ext.ExtensionTestSpec]bool{},
		w:        w,
		human:    reporters.NewDefaultReporter(types.ReporterConfig{Succinct: true, NoColor: true}, progress),
	}
}

func (r *resultReporter) SuiteWillBegin(report types.Report) { r.human.SuiteWillBegin(report) }
func (r *resultReporter) SuiteDidEnd(report types.Report)    { r.human.SuiteDidEnd(report) }

func (r *resultReporter) DidRun(report types.SpecReport) {
	r.human.DidRun(report)
	r.lock.Lock()
	defer r.lock.Unlock()

	if !report.LeafNodeType.Is(types.NodeTypeIt) {
		// suite level nodes (ReportAfterSuite, etc) only matter if they fail
		if report.State.Is(types.SpecStateFailureStates) {
			res := resultFromSpecReport(fmt.Sprintf("[ginkgo-native] %s at %s", report.LeafNodeType, report.LeafNodeLocation), report)
			r.stamp(res, report)
			r.terminalFailures++
			r.w.Write(res)
		}
		return
	}

	spec := r.byKey[reportKey(report)]
	if spec == nil {
		res := resultFromSpecReport(report.FullText(), report)
		res.Result = ext.ResultFailed
		res.Error = fmt.Sprintf("ginkgo reported a spec that was not requested: %s\n%s", report.FullText(), res.Error)
		r.stamp(res, report)
		r.w.Write(res)
		return
	}
	res := resultFromSpecReport(spec.Name, report)
	res.Lifecycle = spec.Lifecycle
	r.stamp(res, report)
	spec.RunAfterEachHooks(res)
	res.Name = spec.Name
	r.reported[spec] = true
	if res.Result == ext.ResultFailed && res.Lifecycle.IsTerminal() {
		r.terminalFailures++
	}
	r.w.Write(res)
}

func (r *resultReporter) stamp(res *ext.ExtensionTestResult, report types.SpecReport) {
	start, end := report.StartTime, report.EndTime
	if start.IsZero() {
		start = time.Now()
	}
	if end.IsZero() {
		end = start
	}
	res.StartTime = dbtime.Ptr(start.UTC())
	res.EndTime = dbtime.Ptr(end.UTC())
	res.Duration = end.Sub(start).Milliseconds()
}

// finish emits failures for any spec that never reported (e.g. its worker crashed) and returns an error
// if there were blocking failures.
func (r *resultReporter) finish(specs ext.ExtensionTestSpecs) error {
	r.lock.Lock()
	defer r.lock.Unlock()
	now := dbtime.Ptr(time.Now().UTC())
	var missing []string
	for _, s := range specs {
		if r.reported[s] {
			continue
		}
		r.reported[s] = true
		missing = append(missing, s.Name)
		r.w.Write(&ext.ExtensionTestResult{
			Name:      s.Name,
			Lifecycle: s.Lifecycle,
			Result:    ext.ResultFailed,
			Error:     "no result was reported for this spec; its ginkgo worker process likely exited or was killed",
			StartTime: now,
			EndTime:   now,
		})
		if s.Lifecycle.IsTerminal() {
			r.terminalFailures++
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%d specs produced no result: %s", len(missing), strings.Join(missing, ", "))
	}
	if r.terminalFailures > 0 {
		return errors.New(fmt.Sprintf("%d tests failed", r.terminalFailures))
	}
	return nil
}
