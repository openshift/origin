package ginkgo

import (
	"bufio"
	"fmt"
	"io"
	"strings"
	"time"
)

// Test names files, as read by run-native --names-file, hold one test name per line, optionally followed by
// a tab and the timeout for each attempt of that test. A timeout set there overrides the test's own
// (ExtensionTestSpec.Timeout or a [Timeout:X] tag), so an orchestrator running tests with run-native can give
// them the timeouts it would have given them running one test per process.

// WriteTestNames writes names, each with its timeout when it has one, in the test names file format.
func WriteTestNames(w io.Writer, names []string, timeouts map[string]time.Duration) error {
	bw := bufio.NewWriter(w)
	for _, name := range names {
		if strings.ContainsAny(name, "\t\n") {
			return fmt.Errorf("test name %q contains a tab or newline", name)
		}
		bw.WriteString(name)
		if timeout := timeouts[name]; timeout > 0 {
			bw.WriteString("\t" + timeout.String())
		}
		bw.WriteString("\n")
	}
	return bw.Flush()
}

// ReadTestNames reads a test names file, returning the names in order and the timeouts set for them.
func ReadTestNames(r io.Reader) ([]string, map[string]time.Duration, error) {
	var names []string
	timeouts := map[string]time.Duration{}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		name, timeout, hasTimeout := strings.Cut(line, "\t")
		names = append(names, name)
		if !hasTimeout {
			continue
		}
		d, err := time.ParseDuration(timeout)
		if err != nil || d <= 0 {
			return nil, nil, fmt.Errorf("invalid timeout %q for test %q", timeout, name)
		}
		timeouts[name] = d
	}
	return names, timeouts, scanner.Err()
}
