package ginkgo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/openshift-eng/openshift-tests-extension/pkg/dbtime"
	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
)

// parentGracePeriod is extra time the parent waits beyond the child's
// --timeout before sending SIGINT, so the child can exit cooperatively
// (e.g. via NodeTimeout) before the parent escalates.
const parentGracePeriod = 2 * time.Minute

// SpawnProcessToRunTestWithEnv is like SpawnProcessToRunTest but merges extra
// environment variables into the child process on top of os.Environ().
// A nil or empty env inherits the parent environment plus SpawnedChildEnv.
func SpawnProcessToRunTestWithEnv(ctx context.Context, testName string, timeout time.Duration, env map[string]string) *extensiontests.ExtensionTestResult {
	return spawnProcess(ctx, testName, timeout, env)
}

func SpawnProcessToRunTest(ctx context.Context, testName string, timeout time.Duration) *extensiontests.ExtensionTestResult {
	return SpawnProcessToRunTestWithEnv(ctx, testName, timeout, nil)
}

func spawnProcess(ctx context.Context, testName string, timeout time.Duration, env map[string]string) *extensiontests.ExtensionTestResult {
	child := runChildProcess(ctx, []string{testName}, timeout, env)
	if child.failed() {
		return newTestResult(testName, extensiontests.ResultFailed, child.start, child.end, child.stdout, child.stderr)
	}

	subcommandResult, parseErr := newTestResultFromOutput(child.stdout)
	if parseErr == nil {
		// even if we have a cmdErr, if we were able to parse the result, trust the output.
		return handleSubprocessResult(subcommandResult, testName, child.start, child.end, child.stdout, child.stderr)
	}

	fmt.Fprintf(child.stderr, "Command Error: %v\n", child.cmdErr)
	fmt.Fprintf(child.stderr, "Deserialization Error: %v\n", parseErr)
	return newTestResult(testName, extensiontests.ResultFailed, child.start, child.end, child.stdout, child.stderr)
}

// SpawnProcessToRunTests runs several tests together in ONE child process (`run-test` with several
// names) and returns the results it reported. It is used for ordered groups, whose members must share a
// process. If the child cannot be started, or its output cannot be parsed, every name gets a failed
// result. Names the child did not report on are absent from the returned slice.
func SpawnProcessToRunTests(ctx context.Context, testNames []string, timeout time.Duration, env map[string]string) []*extensiontests.ExtensionTestResult {
	child := runChildProcess(ctx, testNames, timeout, env)
	failAll := func() []*extensiontests.ExtensionTestResult {
		results := make([]*extensiontests.ExtensionTestResult, 0, len(testNames))
		for _, name := range testNames {
			results = append(results, newTestResult(name, extensiontests.ResultFailed, child.start, child.end, child.stdout, child.stderr))
		}
		return results
	}
	if child.failed() {
		return failAll()
	}

	parsed, parseErr := newTestResultsFromOutput(child.stdout)
	if parseErr != nil {
		fmt.Fprintf(child.stderr, "Command Error: %v\n", child.cmdErr)
		fmt.Fprintf(child.stderr, "Deserialization Error: %v\n", parseErr)
		return failAll()
	}

	results := make([]*extensiontests.ExtensionTestResult, 0, len(parsed))
	for _, res := range parsed {
		results = append(results, handleSubprocessResult(res, res.Name, child.start, child.end, child.stdout, child.stderr))
	}
	return results
}

// childProcess is the outcome of running `run-test` in a child process.
type childProcess struct {
	stdout, stderr *bytes.Buffer
	start, end     time.Time
	cmdErr         error
	setupErr       bool // the child never ran; details are in stderr
}

func (c *childProcess) failed() bool { return c.setupErr }

// runChildProcess execs `run-test` for the given names and waits for it, interrupting it once the timeout
// (plus grace period) has passed.
func runChildProcess(ctx context.Context, testNames []string, timeout time.Duration, env map[string]string) *childProcess {
	parentTimeout := timeout + parentGracePeriod
	// longerCtx is used to backstop the process, but leave termination up to us if possible to allow a double interrupt
	longerCtx, longerCancel := context.WithTimeout(ctx, parentTimeout+15*time.Minute)
	defer longerCancel()
	timeoutCtx, shorterCancel := context.WithTimeout(longerCtx, parentTimeout)
	defer shorterCancel()

	child := &childProcess{stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}, start: time.Now()}

	args := []string{"run-test", "--output=json", fmt.Sprintf("--timeout=%s", timeout)}
	if len(testNames) == 1 {
		args = append(args, testNames[0])
	} else {
		for _, name := range testNames {
			args = append(args, "-n", name)
		}
	}
	command := exec.CommandContext(longerCtx, os.Args[0], args...)
	command.Stdout = child.stdout
	command.Stderr = child.stderr
	mergedEnv, err := mergeEnv(os.Environ(), envWithSpawnedChildMarker(env))
	if err != nil {
		fmt.Fprintf(child.stderr, "Invalid child environment: %v\n", err)
		child.end, child.setupErr = time.Now(), true
		return child
	}
	command.Env = mergedEnv

	err = command.Start()
	if err != nil {
		fmt.Fprintf(child.stderr, "Command Start Error: %v\n", err)
		child.end, child.setupErr = time.Now(), true
		return child
	}

	go func() {
		// interrupt after timeout, or exit early if the process finishes first
		select {
		case <-time.After(parentTimeout):
		case <-timeoutCtx.Done():
		}
		if command.Process != nil {
			_ = command.Process.Signal(syscall.SIGINT)
		}
		// Canceled means the process exited and the context was cancelled — no need to escalate
		if timeoutCtx.Err() == context.Canceled {
			return
		}
		// if the process is hung, send SIGABRT after a grace period for a stack dump
		<-time.After(time.Minute)
		if command.Process != nil {
			_ = command.Process.Signal(syscall.SIGABRT)
		}
	}()

	child.cmdErr = command.Wait()
	child.end = time.Now()
	return child
}

// handleSubprocessResult validates the result type from a parsed subprocess output.
// If the result type is unknown (e.g. empty string caused by stdout JSON pollution),
// it writes a diagnostic to stderr and falls back to a properly-constructed failure
// result using the original test name and timing.
func handleSubprocessResult(parsed *extensiontests.ExtensionTestResult, testName string, start, end time.Time, stdout, stderr *bytes.Buffer) *extensiontests.ExtensionTestResult {
	switch parsed.Result {
	case extensiontests.ResultPassed, extensiontests.ResultFailed, extensiontests.ResultSkipped:
		return parsed
	default:
		fmt.Fprintf(stderr, "subprocess produced invalid result type %q for test %q; likely JSON pollution in stdout\n", parsed.Result, testName)
		return newTestResult(testName, extensiontests.ResultFailed, start, end, stdout, stderr)
	}
}

func newTestResultFromOutput(stdout *bytes.Buffer) (*extensiontests.ExtensionTestResult, error) {
	if len(stdout.Bytes()) == 0 {
		return nil, errors.New("no output from command")
	}

	jsonData, err := extractJSON(stdout.Bytes())
	if err != nil {
		return nil, err
	}

	// when the command runs correctly, we get json or json slice output
	retArray := []extensiontests.ExtensionTestResult{}
	if arrayItemErr := json.Unmarshal(jsonData, &retArray); arrayItemErr == nil {
		if len(retArray) != 1 {
			return nil, fmt.Errorf("expected 1 result, got %d results", len(retArray))
		}
		return &retArray[0], nil
	}

	// when the command runs correctly, we get json output
	ret := &extensiontests.ExtensionTestResult{}
	if singleItemErr := json.Unmarshal(jsonData, ret); singleItemErr != nil {
		return nil, singleItemErr
	}

	return ret, nil
}

// newTestResultsFromOutput parses the output of a `run-test` child that ran several tests.
func newTestResultsFromOutput(stdout *bytes.Buffer) ([]*extensiontests.ExtensionTestResult, error) {
	if len(stdout.Bytes()) == 0 {
		return nil, errors.New("no output from command")
	}

	jsonData, err := extractJSON(stdout.Bytes())
	if err != nil {
		return nil, err
	}

	var retArray []*extensiontests.ExtensionTestResult
	if arrayErr := json.Unmarshal(jsonData, &retArray); arrayErr == nil {
		return retArray, nil
	}

	ret := &extensiontests.ExtensionTestResult{}
	if singleErr := json.Unmarshal(jsonData, ret); singleErr != nil {
		return nil, singleErr
	}
	return []*extensiontests.ExtensionTestResult{ret}, nil
}

// extractJSON finds the first JSON object or array in output, skipping any non-JSON
// lines that precede it (e.g. klog lines, Ginkgo reporter output). It also ignores
// trailing non-JSON content after the JSON payload. This is necessary because extension
// binaries may emit log output to stdout before or after the JSON result, which would
// otherwise cause deserialization failures.
func extractJSON(output []byte) ([]byte, error) {
	lines := bytes.Split(output, []byte("\n"))
	for i, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
			// Calculate byte offset to the start of the JSON content
			offset := 0
			for j := 0; j < i; j++ {
				offset += len(lines[j]) + 1 // +1 for the newline
			}

			var raw json.RawMessage
			dec := json.NewDecoder(bytes.NewReader(output[offset:]))
			if err := dec.Decode(&raw); err != nil {
				continue // not valid JSON, try next candidate line
			}
			return raw, nil
		}
	}

	return nil, fmt.Errorf("no JSON object or array found in output (%d bytes)", len(output))
}

func newTestResult(name string, result extensiontests.Result, start, end time.Time, stdout, stderr *bytes.Buffer) *extensiontests.ExtensionTestResult {
	duration := end.Sub(start)
	dbStart := dbtime.DBTime(start)
	dbEnd := dbtime.DBTime(end)
	ret := &extensiontests.ExtensionTestResult{
		Name:      name,
		Lifecycle: "", // lifecycle is completed one level above this.
		Duration:  int64(duration),
		StartTime: &dbStart,
		EndTime:   &dbEnd,
		Result:    result,
		Details:   nil,
	}

	if stdout != nil && stderr != nil {
		stdoutStr := stdout.String()
		stderrStr := stderr.String()

		ret.Output = fmt.Sprintf("STDOUT:\n%s\n\nSTDERR:\n%s\n", stdoutStr, stderrStr)

		// try to choose the best summary
		switch {
		case len(stderrStr) > 0 && len(stderrStr) < 5000:
			ret.Error = stderrStr
		case len(stderrStr) > 0 && len(stderrStr) >= 5000:
			ret.Error = stderrStr[len(stderrStr)-5000:]

		case len(stdoutStr) > 0 && len(stdoutStr) < 5000:
			ret.Error = stdoutStr
		case len(stdoutStr) > 0 && len(stdoutStr) >= 5000:
			ret.Error = stdoutStr[len(stdoutStr)-5000:]
		}
	}

	return ret
}

// mergeEnv validates and appends extra environment variables to a base slice
// (typically os.Environ()). Duplicate keys are not deduplicated — the last value
// wins per exec.Cmd.Env semantics (Go's os/exec uses the last occurrence).
func mergeEnv(base []string, extra map[string]string) ([]string, error) {
	merged := make([]string, len(base), len(base)+len(extra))
	copy(merged, base)
	for k, v := range extra {
		if k == "" {
			return nil, fmt.Errorf("environment variable name must not be empty")
		}
		if strings.ContainsAny(k, "=\x00") {
			return nil, fmt.Errorf("environment variable name %q contains '=' or NUL", k)
		}
		if strings.ContainsRune(v, '\x00') {
			return nil, fmt.Errorf("environment variable %q contains a NUL value", k)
		}
		merged = append(merged, fmt.Sprintf("%s=%s", k, v))
	}
	return merged, nil
}

func envWithSpawnedChildMarker(env map[string]string) map[string]string {
	out := make(map[string]string, len(env)+1)
	maps.Copy(out, env)
	out[extensiontests.SpawnedChildEnv] = "1"
	return out
}
