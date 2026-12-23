package router

import (
	"strings"
	"testing"

	"github.com/openshift/origin/test/extended/router/h2spec"
)

func TestH2specFailureClassification(t *testing.T) {
	testCases := []struct {
		name              string
		testCase          string
		expectedTransport bool
		expectedReason    string
	}{
		{
			name:              "connection closed during handshake",
			testCase:          `<error>EOF</error>`,
			expectedTransport: true,
			expectedReason:    "EOF",
		},
		{
			name:              "dial timeout",
			testCase:          `<error>dial tcp 3.210.125.3:443: i/o timeout</error>`,
			expectedTransport: true,
			expectedReason:    "dial tcp 3.210.125.3:443: i/o timeout",
		},
		{
			name: "protocol verdict",
			testCase: `<error>GOAWAY Frame (Error Code: PROTOCOL_ERROR)
Connection closed</error>`,
			expectedTransport: false,
			expectedReason:    "GOAWAY Frame (Error Code: PROTOCOL_ERROR)\nConnection closed",
		},
		{
			name: "protocol verdict with an error event as the actual result",
			testCase: `<error>GOAWAY Frame (Error Code: PROTOCOL_ERROR)
Connection closed
Error: unexpected EOF</error>`,
			expectedTransport: false,
			expectedReason:    "GOAWAY Frame (Error Code: PROTOCOL_ERROR)\nConnection closed\nError: unexpected EOF",
		},
		{
			name:              "protocol verdict with escaped line breaks",
			testCase:          `<error>DATA Frame (length:1, flags:0x00)&#xA;Timeout</error>`,
			expectedTransport: false,
			expectedReason:    "DATA Frame (length:1, flags:0x00)\nTimeout",
		},
		{
			name:              "failure element is always a protocol verdict",
			testCase:          `<failure>Timeout</failure>`,
			expectedTransport: false,
			expectedReason:    "Timeout",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			report := `<testsuites>
  <testsuite name="6.9.2. Initial Flow-Control Window Size" package="http2/6.9.2" id="6.9.2" tests="2" skipped="0" failures="0" errors="1">
    <testcase package="http2/6.9.2" classname="passes" time="0.0010"></testcase>
    <testcase package="http2/6.9.2" classname="fails" time="15.2592">` + tc.testCase + `</testcase>
  </testsuite>
</testsuites>`
			testSuites, err := h2spec.DecodeJUnitReport(strings.NewReader(report))
			if err != nil {
				t.Fatalf("unexpected error decoding report: %v", err)
			}

			failures := failingTests(testSuites)
			if len(failures) != 1 {
				t.Fatalf("expected 1 failure, got %d", len(failures))
			}
			f := failures[0]

			if got, expected := f.ID(), "http2/6.9.2.2"; got != expected {
				t.Errorf("expected ID %q, got %q", expected, got)
			}
			if got, expected := f.Section(), "http2/6.9.2/2"; got != expected {
				t.Errorf("expected section %q, got %q", expected, got)
			}
			if got := f.IsTransportError(); got != tc.expectedTransport {
				t.Errorf("expected IsTransportError() %v, got %v", tc.expectedTransport, got)
			}
			if got := f.Reason(); got != tc.expectedReason {
				t.Errorf("expected reason %q, got %q", tc.expectedReason, got)
			}
		})
	}
}

func TestH2specCommand(t *testing.T) {
	testCases := []struct {
		name     string
		sections []string
		expected string
	}{
		{
			name:     "full suite",
			expected: `ingress-operator h2spec --timeout=30 --tls --insecure --strict --host="h2spec-haproxy.ns.svc" --port=8443 --junit-report="/tmp/results"`,
		},
		{
			name:     "selected test cases",
			sections: []string{"http2/6.9.2/1", "http2/6.9.1/1"},
			expected: `ingress-operator h2spec --timeout=30 --tls --insecure --strict --host="h2spec-haproxy.ns.svc" --port=8443 --junit-report="/tmp/results" "http2/6.9.2/1" "http2/6.9.1/1"`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := h2specCommand(30, "h2spec-haproxy.ns.svc", 8443, "/tmp/results", tc.sections...); got != tc.expected {
				t.Errorf("expected:\n%s\ngot:\n%s", tc.expected, got)
			}
		})
	}
}
