package ginkgo

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"

	"github.com/openshift-eng/openshift-tests-extension/pkg/dbtime"
	ext "github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	"github.com/openshift-eng/openshift-tests-extension/pkg/util/sets"
)

// Native execution runs many specs through one ordinary Ginkgo run: the stock ginkgo CLI runs the
// extension binary as a precompiled test suite, so Ginkgo's own parallel protocol, Ordered containers,
// BeforeAll/AfterAll, Serial and FlakeAttempts all behave exactly as they do with `ginkgo -p`.
//
// The pieces, all built on upstream Ginkgo APIs:
//   - `<binary> run-native` (RunNative) writes a small `<name>.test` wrapper script, runs
//     `<binary> ginkgo run --procs=N ... <name>.test`, and turns results into OTE results;
//   - `<binary> ginkgo` is the stock ginkgo CLI, embedded so nothing extra needs to be installed;
//   - `<binary> ginkgo-suite` (RunNativeSuite) is what the wrapper runs: it behaves like a compiled Ginkgo
//     test binary and calls ginkgo.RunSpecs.

// NativeSuiteFailurePrefix starts the names of results for failed suite level nodes (BeforeSuite,
// ReportAfterSuite, ...), which belong to no requested spec.
const NativeSuiteFailurePrefix = "[ginkgo-native]"

const (
	nativeResultsDirArg  = "--ote-results-dir="
	nativeNamesFileArg   = "--ote-names-file="
	nativeSpecTimeoutArg = "--ote-spec-timeout="
	nativeComponentArg   = "--component="
)

// Workers create these files in the results directory, so run-native can tell a worker that finished,
// including its OTE teardown, from one that died after reporting its last spec.
const (
	workerStartedPrefix  = "started-"
	workerFinishedPrefix = "finished-"
)

type NativeOptions struct {
	// Component is passed to worker processes so they resolve the same extension.
	Component string
	// Procs is the number of Ginkgo worker processes.
	Procs int
	// Seed controls spec randomization; 0 lets Ginkgo pick one.
	Seed int64
	// DefaultSpecTimeout applies to specs with no ExtensionTestSpec.Timeout or [Timeout:X] in the name.
	DefaultSpecTimeout time.Duration
	// SpecTimeouts, keyed by test name, override the timeouts specs would otherwise get. Orchestrators set
	// them to give tests the same timeouts as when they run one test per process.
	SpecTimeouts map[string]time.Duration
	// FlakeAttempts maps to Ginkgo's --flake-attempts.
	FlakeAttempts int
	// LabelFilter maps to Ginkgo's --label-filter and also narrows the requested specs.
	LabelFilter string
}

// FilterByGinkgoLabels returns the specs whose Ginkgo labels match a Ginkgo label filter expression.
func FilterByGinkgoLabels(specs ext.ExtensionTestSpecs, labelFilter string) (ext.ExtensionTestSpecs, error) {
	if labelFilter == "" {
		return specs, nil
	}
	matches, err := types.ParseLabelFilter(labelFilter)
	if err != nil {
		return nil, err
	}
	var out ext.ExtensionTestSpecs
	for _, spec := range specs {
		if matches(ginkgoSpecFor(spec).labels) {
			out = append(out, spec)
		}
	}
	return out, nil
}

// RunNative runs specs in one native Ginkgo run, writing one result per spec to w as each spec completes.
// Ginkgo's progress output goes to progress.
func RunNative(ctx context.Context, specs ext.ExtensionTestSpecs, opts NativeOptions, w ext.ResultWriter, progress io.Writer) error {
	if len(specs) == 0 {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "ote-native-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	byName := map[string]*ext.ExtensionTestSpec{}
	var names []string
	timeouts := map[string]time.Duration{}
	for _, spec := range specs {
		if _, dup := byName[spec.Name]; !dup {
			byName[spec.Name] = spec
			names = append(names, spec.Name)
			timeouts[spec.Name] = opts.SpecTimeouts[spec.Name]
			if timeouts[spec.Name] <= 0 {
				timeouts[spec.Name] = spec.EffectiveTimeout(opts.DefaultSpecTimeout)
			}
		}
	}
	var namesBuf bytes.Buffer
	if err := WriteTestNames(&namesBuf, names, timeouts); err != nil {
		return err
	}
	namesFile := filepath.Join(dir, "names")
	if err := os.WriteFile(namesFile, namesBuf.Bytes(), 0o644); err != nil {
		return err
	}
	resultsDir := filepath.Join(dir, "results")
	if err := os.Mkdir(resultsDir, 0o755); err != nil {
		return err
	}

	// The ginkgo CLI only runs precompiled suites named *.test, and runs them from their own directory.
	wrapper := filepath.Join(dir, filepath.Base(self)+".test")
	script := fmt.Sprintf("#!/bin/sh\ncd %s || exit 1\nexec %s ginkgo-suite %s \"$@\"\n",
		shellQuote(cwd), shellQuote(self), shellQuote(nativeComponentArg+opts.Component))
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		return err
	}

	args := []string{"ginkgo", "run",
		"--procs=" + strconv.Itoa(max(1, opts.Procs)),
		"--randomize-all",
		"--timeout=24h",
		"--no-color",
		"--succinct",
		"--silence-skips",
		"--poll-progress-after=10m",
		"--poll-progress-interval=5m",
	}
	if opts.Seed != 0 {
		args = append(args, "--seed="+strconv.FormatInt(opts.Seed, 10))
	}
	if opts.FlakeAttempts > 0 {
		args = append(args, "--flake-attempts="+strconv.Itoa(opts.FlakeAttempts))
	}
	if opts.LabelFilter != "" {
		args = append(args, "--label-filter="+opts.LabelFilter)
	}
	args = append(args, wrapper, "--",
		nativeResultsDirArg+resultsDir,
		nativeNamesFileArg+namesFile,
		nativeSpecTimeoutArg+opts.DefaultSpecTimeout.String(),
	)

	cmd := exec.CommandContext(ctx, self, args...)
	cmd.Stdout = progress
	cmd.Stderr = progress
	// the CLI and its workers share a process group so an interrupt reaches every worker
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGINT) }
	cmd.WaitDelay = 10 * time.Minute
	fmt.Fprintf(progress, "running %d specs natively: %s %s\n", len(names), self, strings.Join(args, " "))
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start the ginkgo CLI: %w", err)
	}

	collector := newResultCollector(resultsDir, byName, w)
	stop := make(chan struct{})
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				collector.collect()
				return
			case <-ticker.C:
				collector.collect()
			}
		}
	}()
	waitErr := cmd.Wait()
	close(stop)
	<-collected
	if waitErr != nil {
		fmt.Fprintf(progress, "ginkgo CLI exited: %v\n", waitErr)
	}
	collector.failMissing(names)
	collector.explainExit(waitErr, ctx.Err())
	return collector.err()
}

// resultCollector forwards the results worker processes append to their result files.
type resultCollector struct {
	dir     string
	byName  map[string]*ext.ExtensionTestSpec
	w       ext.ResultWriter
	offsets map[string]int64

	reported         sets.Set[string]
	missing          []string
	failures         int
	terminalFailures int
}

func newResultCollector(dir string, byName map[string]*ext.ExtensionTestSpec, w ext.ResultWriter) *resultCollector {
	return &resultCollector{dir: dir, byName: byName, w: w, offsets: map[string]int64{}, reported: sets.New[string]()}
}

func (c *resultCollector) collect() {
	files, _ := filepath.Glob(filepath.Join(c.dir, "*.jsonl"))
	for _, path := range files {
		c.collectFile(path)
	}
}

func (c *resultCollector) collectFile(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.Seek(c.offsets[path], io.SeekStart); err != nil {
		return
	}
	reader := bufio.NewReaderSize(f, 1024*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			// a partial line is read again once the worker finishes writing it
			return
		}
		c.offsets[path] += int64(len(line))
		res := &ext.ExtensionTestResult{}
		if err := json.Unmarshal(line, res); err != nil || res.Name == "" {
			continue
		}
		if spec := c.byName[res.Name]; spec != nil {
			if c.reported.Has(res.Name) {
				// e.g. --count style repeats are not supported here; keep the first result
				continue
			}
			c.reported.Insert(res.Name)
			res.Lifecycle = spec.Lifecycle
		} else if !strings.HasPrefix(res.Name, NativeSuiteFailurePrefix) {
			continue
		}
		c.write(res)
	}
}

func (c *resultCollector) write(res *ext.ExtensionTestResult) {
	if res.Result == ext.ResultFailed {
		c.failures++
		if res.Lifecycle.IsTerminal() {
			c.terminalFailures++
		}
	}
	c.w.Write(res)
}

// suiteFailure reports a failure that belongs to no requested spec, e.g. a worker that died in teardown.
func (c *resultCollector) suiteFailure(what, message string) {
	now := dbtime.Ptr(time.Now().UTC())
	c.write(&ext.ExtensionTestResult{
		Name:      NativeSuiteFailurePrefix + " " + what,
		Lifecycle: ext.LifecycleBlocking,
		Result:    ext.ResultFailed,
		Error:     message,
		StartTime: now,
		EndTime:   now,
	})
}

// failMissing fails every spec that never reported, e.g. because its worker process died.
func (c *resultCollector) failMissing(names []string) {
	now := dbtime.Ptr(time.Now().UTC())
	for _, name := range names {
		if c.reported.Has(name) {
			continue
		}
		spec := c.byName[name]
		c.missing = append(c.missing, name)
		c.write(&ext.ExtensionTestResult{
			Name:      name,
			Lifecycle: spec.Lifecycle,
			Result:    ext.ResultFailed,
			Error:     "no result was reported for this spec; its ginkgo worker process likely exited or was killed",
			StartTime: now,
			EndTime:   now,
		})
	}
}

// explainExit makes sure a run that went wrong after its specs reported cannot pass: a worker that never
// finished its teardown, or a ginkgo CLI that failed although nothing else did, becomes a suite failure.
// Missing specs and failures already reported explain an unsuccessful exit by themselves.
func (c *resultCollector) explainExit(waitErr, ctxErr error) {
	if ctxErr != nil || len(c.missing) > 0 {
		return
	}
	started, _ := filepath.Glob(filepath.Join(c.dir, workerStartedPrefix+"*"))
	unfinished := 0
	for _, path := range started {
		proc := strings.TrimPrefix(filepath.Base(path), workerStartedPrefix)
		if _, err := os.Stat(filepath.Join(c.dir, workerFinishedPrefix+proc)); err != nil {
			unfinished++
			c.suiteFailure("worker process "+proc,
				fmt.Sprintf("ginkgo worker process %s exited after its last spec without finishing its teardown (ginkgo CLI: %v); see its output above", proc, waitErr))
		}
	}
	if waitErr != nil && unfinished == 0 && c.failures == 0 {
		c.suiteFailure("ginkgo CLI",
			fmt.Sprintf("the ginkgo CLI failed (%v) although every spec reported without failing; see its output above", waitErr))
	}
}

// err summarizes the run for the run-native exit code.
func (c *resultCollector) err() error {
	if len(c.missing) > 0 {
		return fmt.Errorf("%d specs produced no result: %s", len(c.missing), strings.Join(c.missing, ", "))
	}
	if c.terminalFailures > 0 {
		return fmt.Errorf("%d tests failed", c.terminalFailures)
	}
	return nil
}

// RunNativeSuite makes this process behave like a compiled Ginkgo test binary run by the ginkgo CLI. args
// are the arguments the CLI passed: Ginkgo flags, go test flags, and our own after "--".
func RunNativeSuite(specs ext.ExtensionTestSpecs, args []string) error {
	var resultsDir, namesFile string
	var defaultTimeout time.Duration
	var ginkgoArgs []string
	for _, arg := range args {
		switch {
		case strings.HasPrefix(arg, nativeResultsDirArg):
			resultsDir = strings.TrimPrefix(arg, nativeResultsDirArg)
		case strings.HasPrefix(arg, nativeNamesFileArg):
			namesFile = strings.TrimPrefix(arg, nativeNamesFileArg)
		case strings.HasPrefix(arg, nativeSpecTimeoutArg):
			d, err := time.ParseDuration(strings.TrimPrefix(arg, nativeSpecTimeoutArg))
			if err != nil {
				return fmt.Errorf("invalid %s: %w", nativeSpecTimeoutArg, err)
			}
			defaultTimeout = d
		case strings.HasPrefix(arg, "--test.") || strings.HasPrefix(arg, "-test."):
			// go test flags; this is not a go test binary
		default:
			ginkgoArgs = append(ginkgoArgs, arg)
		}
	}
	if resultsDir == "" {
		return errors.New("ginkgo-suite is run by run-native, which passes " + nativeResultsDirArg)
	}

	suiteConfig, reporterConfig := ginkgo.GinkgoConfiguration()
	if err := parseGinkgoFlags(ginkgoArgs, &suiteConfig, &reporterConfig); err != nil {
		return err
	}

	// Ginkgo selects and reports specs by its own text, which may differ from the OTE name.
	byText := map[string]*ext.ExtensionTestSpec{}
	timeouts := map[string]time.Duration{}
	requested := sets.New[string](specs.Names()...)
	var requestedTimeouts map[string]time.Duration
	if namesFile != "" {
		names, nameTimeouts, err := readNames(namesFile)
		if err != nil {
			return err
		}
		requested = sets.New[string](names...)
		requestedTimeouts = nameTimeouts
	}
	var texts []string
	for _, spec := range specs {
		if !requested.Has(spec.Name) {
			continue
		}
		text := ginkgoSpecFor(spec).text
		byText[text] = spec
		timeouts[text] = requestedTimeouts[spec.Name]
		if timeouts[text] <= 0 {
			timeouts[text] = spec.EffectiveTimeout(defaultTimeout)
		}
		texts = append(texts, text)
	}
	if len(texts) == 0 {
		return errors.New("none of the requested specs belong to this extension")
	}
	// Only the requested specs may run, never other specs that happen to be linked into the binary.
	suiteConfig.FocusStrings = append(suiteConfig.FocusStrings, exactNamesFocus(texts))

	results, err := os.OpenFile(filepath.Join(resultsDir, fmt.Sprintf("proc-%d.jsonl", suiteConfig.ParallelProcess)),
		os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer results.Close()
	var resultsLock sync.Mutex
	writeResult := func(res *ext.ExtensionTestResult) {
		data, err := json.Marshal(res)
		if err != nil {
			fmt.Fprintf(os.Stderr, "unable to encode result for %s: %v\n", res.Name, err)
			return
		}
		resultsLock.Lock()
		defer resultsLock.Unlock()
		if _, err := results.Write(append(data, '\n')); err != nil {
			fmt.Fprintf(os.Stderr, "unable to record result for %s: %v\n", res.Name, err)
		}
	}

	proc := strconv.Itoa(suiteConfig.ParallelProcess)
	if err := os.WriteFile(filepath.Join(resultsDir, workerStartedPrefix+proc), nil, 0o644); err != nil {
		return err
	}
	suiteFailure := func(what string, err error) {
		now := dbtime.Ptr(time.Now().UTC())
		writeResult(&ext.ExtensionTestResult{
			Name:      fmt.Sprintf("%s %s on worker process %s", NativeSuiteFailurePrefix, what, proc),
			Lifecycle: ext.LifecycleBlocking,
			Result:    ext.ResultFailed,
			Error:     err.Error(),
			StartTime: now,
			EndTime:   now,
		})
	}

	configureGinkgo()
	beforeAllErr := recoverHook("OTE BeforeAll hook", specs.RunBeforeAllHooks)
	if beforeAllErr != nil {
		suiteFailure("OTE BeforeAll hook", beforeAllErr)
	}
	// OTE hooks become ordinary top level Ginkgo nodes
	ginkgo.BeforeEach(func() {
		if beforeAllErr != nil {
			ginkgo.Fail(fmt.Sprintf("not run: this worker's OTE BeforeAll hook failed: %v", beforeAllErr))
		}
		if spec := byText[ginkgo.CurrentSpecReport().FullText()]; spec != nil {
			spec.RunBeforeEachHooks()
		}
	})
	ginkgo.ReportAfterEach(func(report types.SpecReport) {
		spec := byText[report.FullText()]
		if spec == nil {
			return
		}
		if report.State.Is(types.SpecStateSkipped) && report.NumAttempts == 0 && report.Failure.IsZero() {
			// filtered out of this run
			return
		}
		res := resultFromSpecReport(spec.Name, report)
		res.Lifecycle = spec.Lifecycle
		stampTimes(res, report)
		spec.RunAfterEachHooks(res)
		res.Name = spec.Name
		writeResult(res)
	})
	ginkgo.ReportAfterSuite("OTE suite level failures", func(report types.Report) {
		for _, r := range report.SpecReports {
			if r.LeafNodeType.Is(types.NodeTypeIt) || !r.State.Is(types.SpecStateFailureStates) {
				continue
			}
			res := resultFromSpecReport(fmt.Sprintf("%s %s at %s", NativeSuiteFailurePrefix, r.LeafNodeType, r.LeafNodeLocation), r)
			stampTimes(res, r)
			writeResult(res)
		}
	})

	passed := ginkgo.RunSpecs(ginkgoTestingT{}, suiteDescription, suiteConfig, reporterConfig, specTimeoutAroundNode(timeouts))
	// OTE teardown runs after Ginkgo has reported its last spec, so its failures need reporting here
	afterAllErr := recoverHook("OTE AfterAll hook", specs.RunAfterAllHooks)
	if afterAllErr != nil {
		suiteFailure("OTE AfterAll hook", afterAllErr)
	}
	if err := os.WriteFile(filepath.Join(resultsDir, workerFinishedPrefix+proc), nil, 0o644); err != nil {
		return err
	}
	if err := errors.Join(beforeAllErr, afterAllErr); err != nil {
		return err
	}
	if !passed {
		return errors.New("ginkgo reported failures")
	}
	return nil
}

// recoverHook runs OTE hooks, turning a panic, including a Ginkgo or Gomega failure outside any spec, into
// an error.
func recoverHook(what string, run func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s panicked: %v\n%s", what, r, debug.Stack())
		}
	}()
	run()
	return nil
}

// parseGinkgoFlags parses the flags the ginkgo CLI passes to a test binary. Ginkgo normally registers them
// on flag.CommandLine, which binaries are free to replace (openshift-tests does), so use our own flag set.
func parseGinkgoFlags(args []string, suiteConfig *types.SuiteConfig, reporterConfig *types.ReporterConfig) error {
	var flags types.GinkgoFlags
	for _, f := range types.SuiteConfigFlags.CopyAppend(types.ParallelConfigFlags...).CopyAppend(types.ReporterConfigFlags...) {
		if strings.HasPrefix(f.KeyPath, "D.") {
			// deprecated flags bind to a type Ginkgo keeps private
			continue
		}
		flags = append(flags, f)
	}
	fs := flag.NewFlagSet("ginkgo-suite", flag.ContinueOnError)
	ginkgoFlags, err := types.NewAttachedGinkgoFlagSet(fs, flags.WithPrefix("ginkgo"),
		map[string]any{"S": suiteConfig, "R": reporterConfig}, types.FlagSections, types.GinkgoFlagSection{})
	if err != nil {
		return err
	}
	if _, err := ginkgoFlags.Parse(args); err != nil {
		return fmt.Errorf("parsing ginkgo flags: %w", err)
	}
	return nil
}

func readNames(path string) ([]string, map[string]time.Duration, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	return ReadTestNames(f)
}

func stampTimes(res *ext.ExtensionTestResult, report types.SpecReport) {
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

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}
