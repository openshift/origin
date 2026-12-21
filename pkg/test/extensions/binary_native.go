package extensions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift-eng/openshift-tests-extension/pkg/dbtime"
	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	otegingko "github.com/openshift-eng/openshift-tests-extension/pkg/ginkgo"
)

// ErrNativeUnsupported is returned when an extension binary predates the run-native command.
var ErrNativeUnsupported = errors.New("extension binary does not support run-native")

// NativeRunOptions configures RunNative.
type NativeRunOptions struct {
	Procs       int
	Seed        int64
	SpecTimeout time.Duration
	// Timeouts, keyed by test name, override SpecTimeout and the timeouts the binary would give tests itself.
	Timeouts map[string]time.Duration
	// LogDir, if set, receives the binary's stderr (ginkgo progress and worker output).
	LogDir string
}

// NativeSuiteFailurePrefix marks results for failed suite level nodes rather than requested tests.
const NativeSuiteFailurePrefix = "[ginkgo-native]"

// Name is the binary's file name, for logs and synthetic results.
func (b *TestBinary) Name() string {
	return filepath.Base(b.binaryPath)
}

var nativeSupport sync.Map // binaryPath -> bool

// SupportsNative reports whether the binary implements run-native. Knowing this before scheduling lets
// legacy binaries share a single process-per-test pool instead of each taking a slice of parallelism.
func (b *TestBinary) SupportsNative(ctx context.Context) bool {
	if v, ok := nativeSupport.Load(b.binaryPath); ok {
		return v.(bool)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, b.binaryPath, "run-native", "--help").CombinedOutput()
	supported := err == nil && !strings.Contains(string(out), `unknown command "run-native"`)
	if err != nil && !strings.Contains(string(out), `unknown command "run-native"`) {
		logrus.WithError(err).Warningf("Unable to determine run-native support for %s, assuming unsupported", filepath.Base(b.binaryPath))
	}
	if ctx.Err() == nil {
		nativeSupport.Store(b.binaryPath, supported)
	}
	return supported
}

// RunNative executes the named tests in a single native Ginkgo invocation of the extension binary
// (`run-native`), using Ginkgo's own parallel protocol with opts.Procs worker processes. onResult is
// called as each test completes. Every requested test gets exactly one result. Failures of suite level
// nodes are also passed to onResult, with names starting with NativeSuiteFailurePrefix.
func (b *TestBinary) RunNative(ctx context.Context, env []string, opts NativeRunOptions, names []string,
	onResult func(*ExtensionTestResult)) error {
	reported := sets.New[string]()
	err := b.runNative(ctx, env, opts, names, func(result *ExtensionTestResult) {
		reported.Insert(result.Name)
		onResult(result)
	})
	if err != nil && !errors.Is(err, ErrNativeUnsupported) {
		// e.g. the binary could not be started: never leave a requested test without a result
		now := time.Now()
		var source Source
		if b.info != nil {
			source = b.info.Source
		}
		for _, name := range names {
			if reported.Has(name) {
				continue
			}
			onResult(&ExtensionTestResult{
				ExtensionTestResult: &extensiontests.ExtensionTestResult{
					Name:      name,
					Result:    extensiontests.ResultFailed,
					Error:     fmt.Sprintf("native execution failed: %v", err),
					StartTime: dbtime.Ptr(now),
					EndTime:   dbtime.Ptr(now),
				},
				Source: source,
			})
		}
	}
	return err
}

func (b *TestBinary) runNative(ctx context.Context, env []string, opts NativeRunOptions, names []string,
	onResult func(*ExtensionTestResult)) error {
	binName := filepath.Base(b.binaryPath)
	info, err := b.Info(ctx)
	if err != nil {
		return fmt.Errorf("fetching info for %s: %w", binName, err)
	}
	env = append(env, fmt.Sprintf("EXTENSION_ARTIFACT_DIR=%s", info.ExtensionArtifactDir))

	namesFile, err := os.CreateTemp("", "native-names-*")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.Remove(namesFile.Name()); err != nil {
			logrus.WithError(err).Warningf("Unable to remove %s", namesFile.Name())
		}
	}()
	writeErr := otegingko.WriteTestNames(namesFile, names, opts.Timeouts)
	if err := errors.Join(writeErr, namesFile.Close()); err != nil {
		return fmt.Errorf("writing test names for %s: %w", binName, err)
	}

	args := []string{"run-native", "-o", "jsonl",
		"--names-file", namesFile.Name(),
		"--procs", strconv.Itoa(max(1, opts.Procs)),
		"--seed", strconv.FormatInt(opts.Seed, 10),
		"--spec-timeout", opts.SpecTimeout.String(),
	}
	cmd := exec.CommandContext(ctx, b.binaryPath, args...)
	cmd.Env = env
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGINT) }
	cmd.WaitDelay = 10 * time.Minute

	// keep the tail of stderr to detect old binaries and to explain missing results
	stderrTail := &tailBuffer{max: 64 * 1024}
	var stderr io.Writer = stderrTail
	if opts.LogDir != "" {
		logPath := filepath.Join(opts.LogDir, fmt.Sprintf("native-%s-%d.log", binName, time.Now().UnixNano()))
		logFile, err := os.Create(logPath)
		if err != nil {
			// the log is an artifact; the run can go on without it
			logrus.WithError(err).Warningf("Unable to create %s, %s output will only be summarized", logPath, binName)
		} else {
			defer func() {
				if err := logFile.Close(); err != nil {
					logrus.WithError(err).Warningf("Unable to write %s", logPath)
				}
			}()
			stderr = io.MultiWriter(stderrTail, logFile)
		}
	}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	expected := sets.New[string](names...)
	failed := false
	scanErr := readNativeResults(stdout, maxNativeResultLine, func(result *ExtensionTestResult) {
		if !expected.Has(result.Name) {
			if strings.HasPrefix(result.Name, NativeSuiteFailurePrefix) {
				// suite level failures (BeforeSuite, OTE teardown, ...) have no test of their own;
				// forward them so the caller can fail the run
				logrus.Warningf("%s: suite level failure: %s: %s", binName, result.Name, result.Error)
				failed = true
				result.Source = b.info.Source
				onResult(result)
			} else {
				logrus.Warningf("%s returned an unexpected or duplicate result: %s", binName, result.Name)
			}
			return
		}
		expected.Delete(result.Name)
		if result.Result == extensiontests.ResultFailed {
			failed = true
		}
		result.Source = b.info.Source
		onResult(result)
	})
	if scanErr != nil {
		// Nothing reads the child's stdout any more, so it could block writing to it forever: stop it,
		// and keep draining so it can exit.
		logrus.WithError(scanErr).Errorf("%s: unable to read run-native results, stopping it", binName)
		if err := cmd.Cancel(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			logrus.WithError(err).Warningf("%s: unable to interrupt run-native", binName)
		}
		go func() {
			if _, err := io.Copy(io.Discard, stdout); err != nil && !errors.Is(err, os.ErrClosed) {
				logrus.WithError(err).Debugf("%s: draining run-native output", binName)
			}
		}()
	}
	waitErr := cmd.Wait()

	if expected.Len() == len(names) && scanErr == nil && strings.Contains(stderrTail.String(), `unknown command "run-native"`) {
		return ErrNativeUnsupported
	}
	now := time.Now()
	for _, name := range sets.List(expected) {
		onResult(&ExtensionTestResult{
			ExtensionTestResult: &extensiontests.ExtensionTestResult{
				Name:      name,
				Result:    extensiontests.ResultFailed,
				Error:     fmt.Sprintf("%s run-native did not produce a result for this test (exit: %v, scan: %v)", binName, waitErr, scanErr),
				Output:    stderrTail.String(),
				StartTime: dbtime.Ptr(now),
				EndTime:   dbtime.Ptr(now),
			},
			Source: b.info.Source,
		})
	}
	// An unsuccessful exit that no failed test or suite failure explains, or results that could not be read,
	// must still fail the run: otherwise it passes whenever every requested test passed.
	if ctx.Err() == nil && (scanErr != nil || (waitErr != nil && !failed && expected.Len() == 0)) {
		onResult(&ExtensionTestResult{
			ExtensionTestResult: &extensiontests.ExtensionTestResult{
				Name:      fmt.Sprintf("%s run-native", NativeSuiteFailurePrefix),
				Result:    extensiontests.ResultFailed,
				Error:     fmt.Sprintf("%s run-native failed without a failing test to explain it (exit: %v, scan: %v)", binName, waitErr, scanErr),
				Output:    stderrTail.String(),
				StartTime: dbtime.Ptr(now),
				EndTime:   dbtime.Ptr(now),
			},
			Source: b.info.Source,
		})
	}
	return nil
}

// maxNativeResultLine bounds a single JSONL result from run-native. A variable so tests can lower it.
var maxNativeResultLine = 256 * 1024 * 1024

// readNativeResults passes each JSONL result in r to onResult, until r ends or a line cannot be read.
func readNativeResults(r io.Reader, maxLine int, onResult func(*ExtensionTestResult)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, min(1024*1024, maxLine)), maxLine)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		result := &ExtensionTestResult{}
		if err := json.Unmarshal(line, result); err != nil || result.ExtensionTestResult == nil ||
			result.Name == "" || result.Result == "" {
			continue
		}
		onResult(result)
	}
	return scanner.Err()
}

type tailBuffer struct {
	lock sync.Mutex
	buf  bytes.Buffer
	max  int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.lock.Lock()
	defer t.lock.Unlock()
	t.buf.Write(p)
	if over := t.buf.Len() - t.max; over > 0 {
		t.buf.Next(over)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.lock.Lock()
	defer t.lock.Unlock()
	return t.buf.String()
}
