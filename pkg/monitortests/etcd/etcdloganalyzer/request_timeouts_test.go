package etcdloganalyzer

import (
	"strings"
	"testing"
	"time"

	"github.com/openshift/origin/pkg/monitor/monitorapi"
	"github.com/openshift/origin/pkg/monitortestlibrary/podaccess"
)

var etcdLocator = monitorapi.Locator{
	Type: monitorapi.LocatorTypeContainer,
	Keys: map[monitorapi.LocatorKey]string{
		"node":      "master-1",
		"pod":       "etcd-master-1",
		"container": "etcd",
		"namespace": "openshift-etcd",
	},
}

func etcdEvent(t *testing.T, line string) monitorapi.Interval {
	t.Helper()
	mock := &mockRecorder{}
	recorder := newEtcdRecorder(mock)
	recorder.HandleLogLine(podaccess.LogLineContent{Locator: etcdLocator, Instant: time.Now(), Line: line})
	if len(mock.intervals) != 1 {
		t.Fatalf("expected 1 interval for %s, got %d", line, len(mock.intervals))
	}
	return mock.intervals[0]
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	ret, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatal(err)
	}
	return ret
}

func TestTimedEtcdEvents(t *testing.T) {
	stall := etcdEvent(t, `{"level":"warn","ts":"2026-12-03T19:37:59.973874Z","caller":"wal/wal.go:862","msg":"slow fdatasync","took":"3.847373729s","expected-duration":"1s"}`)
	if stall.Message.Reason != reasonSlowFdatasync || stall.Source != monitorapi.SourceEtcdLog {
		t.Errorf("unexpected stall interval %v", stall)
	}
	if want := mustTime(t, "2026-12-03T19:37:56.126500271Z"); !stall.From.Equal(want) {
		t.Errorf("stall From = %v, want %v", stall.From, want)
	}
	if want := mustTime(t, "2026-12-03T19:37:59.973874Z"); !stall.To.Equal(want) {
		t.Errorf("stall To = %v, want %v", stall.To, want)
	}

	transfer := etcdEvent(t, `{"level":"info","ts":"2026-12-06T10:57:44.814912Z","caller":"etcdserver/server.go:1282","msg":"leadership transfer finished","local-member-id":"50c3e711c90e09bf","old-leader-member-id":"50c3e711c90e09bf","new-leader-member-id":"521ae5fc9a9fbfdd","took":"100.30756ms"}`)
	if transfer.Message.Reason != reasonLeadershipTransfer {
		t.Errorf("unexpected transfer interval %v", transfer)
	}
	if transfer.Message.Annotations[monitorapi.AnnotationPreviousEtcdLeader] != "50c3e711c90e09bf" ||
		transfer.Message.Annotations[monitorapi.AnnotationEtcdLeader] != "521ae5fc9a9fbfdd" {
		t.Errorf("unexpected transfer annotations %v", transfer.Message.Annotations)
	}
	if want := mustTime(t, "2026-12-06T10:57:44.71460444Z"); !transfer.From.Equal(want) {
		t.Errorf("transfer From = %v, want %v", transfer.From, want)
	}

	// short fsyncs only go into the per-minute batch
	mock := &mockRecorder{}
	newEtcdRecorder(mock).HandleLogLine(podaccess.LogLineContent{
		Locator: etcdLocator,
		Line:    `{"level":"warn","ts":"2026-12-03T19:34:36.277380Z","caller":"wal/wal.go:862","msg":"slow fdatasync","took":"1.251176575s","expected-duration":"1s"}`,
	})
	if len(mock.intervals) != 0 {
		t.Errorf("expected no immediate interval for a 1.25s fsync, got %v", mock.intervals)
	}
}

func e2eFinished(t *testing.T, name, failure, failedAt string) monitorapi.Interval {
	at := mustTime(t, failedAt)
	return monitorapi.NewInterval(monitorapi.SourceE2ETest, monitorapi.Error).
		Locator(monitorapi.NewLocator().E2ETest(name)).
		Message(monitorapi.NewMessage().
			Reason(monitorapi.E2ETestFinished).
			WithAnnotation(monitorapi.AnnotationStatus, "Failed").
			WithAnnotation(monitorapi.AnnotationFailure, failure).
			WithAnnotation(monitorapi.AnnotationFailedAt, failedAt).
			HumanMessage("finished")).
		Build(at.Add(5*time.Second), at.Add(5*time.Second))
}

func e2eInforming(t *testing.T, name, failure, failedAt string) monitorapi.Interval {
	interval := e2eFinished(t, name, failure, failedAt)
	interval.Message.Annotations[monitorapi.AnnotationInforming] = "true"
	return interval
}

func e2ePassed(name string, at time.Time) monitorapi.Interval {
	return e2eRetried(name, "Passed", at)
}

func e2eRetried(name, status string, at time.Time) monitorapi.Interval {
	return monitorapi.NewInterval(monitorapi.SourceE2ETest, monitorapi.Info).
		Locator(monitorapi.NewLocator().E2ETest(name)).
		Message(monitorapi.NewMessage().
			Reason(monitorapi.E2ETestFinished).
			WithAnnotation(monitorapi.AnnotationStatus, status).
			HumanMessage("finished")).
		Build(at, at)
}

func TestE2EFailuresCausedByEtcdTimeouts(t *testing.T) {
	// leader stall and transfer taken from real 5.1 Azure and GCP runs, with the failures they caused
	stall := etcdEvent(t, `{"level":"warn","ts":"2026-12-03T20:29:01.392Z","msg":"slow fdatasync","took":"3.664874002s"}`)
	transfer := etcdEvent(t, `{"level":"info","ts":"2026-12-06T10:57:44.814912Z","msg":"leadership transfer finished","old-leader-member-id":"50c3e711c90e09bf","new-leader-member-id":"521ae5fc9a9fbfdd","took":"100.30756ms"}`)
	const timedOut = "fail [k8s.io/kubernetes/openshift-hack/e2e/namespace.go:86]: etcdserver: request timed out"

	tests := []struct {
		name         string
		intervals    monitorapi.Intervals
		wantFailed   map[string]bool
		wantFlaked   map[string]bool
		wantInOutput string
	}{
		{
			name:         "failure 26.5s after a leader disk stall",
			intervals:    monitorapi.Intervals{stall, transfer, e2eFinished(t, "test-a", timedOut, "2026-12-03T20:29:27.900Z")},
			wantFailed:   map[string]bool{leaderDiskStallTimeoutTestName: true},
			wantInOutput: `e2e test "test-a" failed at 20:29:27.900`,
		},
		{
			name:         "failure 27.0s after a leadership transfer",
			intervals:    monitorapi.Intervals{stall, transfer, e2eFinished(t, "test-b", timedOut, "2026-12-06T10:58:11.736Z")},
			wantFailed:   map[string]bool{leadershipTransferTimeoutTestName: true},
			wantInOutput: "leadership transferred from 50c3e711c90e09bf to 521ae5fc9a9fbfdd",
		},
		{
			name:         "informing test failure only flakes",
			intervals:    monitorapi.Intervals{transfer, e2eInforming(t, "test-e", timedOut, "2026-12-06T10:58:11.736Z")},
			wantFlaked:   map[string]bool{leadershipTransferTimeoutTestName: true},
			wantInOutput: `e2e test "test-e"`,
		},
		{
			name: "failure that passed on retry only flakes",
			intervals: monitorapi.Intervals{transfer, e2eFinished(t, "test-f", timedOut, "2026-12-06T10:58:11.736Z"),
				e2ePassed("test-f", mustTime(t, "2026-12-06T11:30:00Z"))},
			wantFlaked:   map[string]bool{leadershipTransferTimeoutTestName: true},
			wantInOutput: `e2e test "test-f"`,
		},
		{
			name: "failure whose retry skipped only flakes",
			intervals: monitorapi.Intervals{transfer, e2eFinished(t, "test-g", timedOut, "2026-12-06T10:58:11.736Z"),
				e2eRetried("test-g", "Skipped", mustTime(t, "2026-12-06T11:30:00Z"))},
			wantFlaked:   map[string]bool{leadershipTransferTimeoutTestName: true},
			wantInOutput: `e2e test "test-g"`,
		},
		{
			name:      "timeout too long after the transfer",
			intervals: monitorapi.Intervals{transfer, e2eFinished(t, "test-c", timedOut, "2026-12-06T10:59:30Z")},
		},
		{
			name:      "failure that is not an etcd timeout",
			intervals: monitorapi.Intervals{transfer, e2eFinished(t, "test-d", "fail [foo.go:1]: timed out waiting for the condition", "2026-12-06T10:58:11.736Z")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			junits := testE2EFailuresCausedByEtcdTimeouts(tt.intervals)
			flaked := map[string]bool{}
			output := ""
			passed := map[string]bool{}
			for _, j := range junits {
				if j.FailureOutput != nil {
					flaked[j.Name] = true
					output += j.FailureOutput.Output
				} else {
					passed[j.Name] = true
				}
			}
			for _, name := range []string{leaderDiskStallTimeoutTestName, leadershipTransferTimeoutTestName} {
				gotFailed := flaked[name] && !passed[name]
				gotFlaked := flaked[name] && passed[name]
				if !flaked[name] && !passed[name] {
					t.Errorf("no result for %q", name)
				}
				if gotFailed != tt.wantFailed[name] || gotFlaked != tt.wantFlaked[name] {
					t.Errorf("%q failed=%v flaked=%v, want failed=%v flaked=%v\n%s",
						name, gotFailed, gotFlaked, tt.wantFailed[name], tt.wantFlaked[name], output)
				}
			}
			if !strings.Contains(output, tt.wantInOutput) {
				t.Errorf("output does not contain %q:\n%s", tt.wantInOutput, output)
			}
		})
	}
}
