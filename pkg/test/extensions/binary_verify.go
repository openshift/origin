package extensions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// ErrVerifyUnsupported is returned when an extension binary predates the verify command.
var ErrVerifyUnsupported = errors.New("extension binary does not support verify")

// ConventionViolation mirrors OTE's ginkgo.Violation as reported by `<binary> verify -o json`.
type ConventionViolation struct {
	Spec     string `json:"spec,omitempty"`
	Location string `json:"location,omitempty"`
	Problem  string `json:"problem"`
}

func (v ConventionViolation) String() string {
	var b strings.Builder
	if v.Spec != "" {
		fmt.Fprintf(&b, "%s: ", v.Spec)
	}
	b.WriteString(v.Problem)
	if v.Location != "" {
		fmt.Fprintf(&b, " (%s)", v.Location)
	}
	return b.String()
}

// VerifyNativeConventions runs the binary's OTE verify command, which checks its Ginkgo specs follow the
// conventions needed to run them as a native Ginkgo suite.
func (b *TestBinary) VerifyNativeConventions(ctx context.Context) ([]ConventionViolation, error) {
	var stdout, stderr bytes.Buffer
	verifyCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(verifyCtx, b.binaryPath, "verify", "-o", "json")
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if runErr != nil && strings.Contains(stderr.String(), `unknown command "verify"`) {
		return nil, ErrVerifyUnsupported
	}

	// verify exits non-zero when it finds violations, so the JSON report decides the outcome.
	jsonData, err := extractJSON(stdout.Bytes())
	if err != nil {
		return nil, fmt.Errorf("'%s verify' failed: %v\nOutput: %s", b.Name(), runErr, lastLines(stderr.String(), 20))
	}
	var violations []ConventionViolation
	if err := json.Unmarshal(jsonData, &violations); err != nil {
		return nil, fmt.Errorf("parsing '%s verify' output: %w", b.Name(), err)
	}
	if runErr != nil && len(violations) == 0 {
		return nil, fmt.Errorf("'%s verify' failed: %v\nOutput: %s", b.Name(), runErr, lastLines(stderr.String(), 20))
	}
	return violations, nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
