package etcddiskmetricsintervals

import (
	"math"
	"strings"
	"testing"
	"time"

	prometheustypes "github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openshift/origin/pkg/monitor/monitorapi"
)

var start = time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)

// samples returns values at queryStep intervals starting at start.
func samples(values ...float64) []prometheustypes.SamplePair {
	var ret []prometheustypes.SamplePair
	for i, v := range values {
		ret = append(ret, prometheustypes.SamplePair{
			Timestamp: prometheustypes.TimeFromUnixNano(start.Add(time.Duration(i) * queryStep).UnixNano()),
			Value:     prometheustypes.SampleValue(v),
		})
	}
	return ret
}

func at(steps int) time.Time { return start.Add(time.Duration(steps) * queryStep) }

func TestSlowOpThreshold(t *testing.T) {
	for heartbeat, want := range map[time.Duration]string{
		100 * time.Millisecond: "0.256",
		500 * time.Millisecond: "1.024",
		128 * time.Millisecond: "0.256",
		10 * time.Second:       "8.192",
	} {
		if got := slowOpThreshold(heartbeat); got != want {
			t.Errorf("slowOpThreshold(%v) = %s, want %s", heartbeat, got, want)
		}
	}
}

func TestSlowOpsQuery(t *testing.T) {
	got := slowOpsQuery(diskMetrics[1], "0.256")
	for _, want := range []string{
		`increase(etcd_disk_wal_fsync_duration_seconds_count{job=~".*etcd.*"}[60s])`,
		`increase(etcd_disk_wal_fsync_duration_seconds_bucket{job=~".*etcd.*",le="0.256"}[60s])`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("query %q does not contain %q", got, want)
		}
	}
}

func TestHeartbeatInterval(t *testing.T) {
	etcdPod := func(env ...corev1.EnvVar) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "etcd-master-0", Namespace: "openshift-etcd", Labels: map[string]string{"app": "etcd"}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "etcdctl"}, {Name: "etcd", Env: env}}},
		}
	}
	tests := []struct {
		name string
		pods []*corev1.Pod
		want time.Duration
	}{
		{name: "no etcd pods", want: defaultHeartbeatInterval},
		{name: "pod without the variable", pods: []*corev1.Pod{etcdPod()}, want: defaultHeartbeatInterval},
		{name: "azure", pods: []*corev1.Pod{etcdPod(corev1.EnvVar{Name: "ETCD_HEARTBEAT_INTERVAL", Value: "500"})}, want: 500 * time.Millisecond},
		{name: "unparseable", pods: []*corev1.Pod{etcdPod(corev1.EnvVar{Name: "ETCD_HEARTBEAT_INTERVAL", Value: "fast"})}, want: defaultHeartbeatInterval},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			for _, pod := range tt.pods {
				if _, err := client.CoreV1().Pods(pod.Namespace).Create(t.Context(), pod, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if got := heartbeatInterval(t.Context(), client); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSlowPeriods(t *testing.T) {
	nan := math.NaN()
	tests := []struct {
		name   string
		values []prometheustypes.SamplePair
		want   []slowPeriod
	}{
		{
			name:   "no slow operations",
			values: samples(0, 0, 0.3, 0),
		},
		{
			name:   "a single slow operation is recorded",
			values: samples(0, 1.9, 0),
			want:   []slowPeriod{{from: at(1), to: at(1), peak: 1.9}},
		},
		{
			name:   "consecutive samples form one period with its peak",
			values: samples(0, 2, 6, 2, 0, 0, 1, 0),
			want:   []slowPeriod{{from: at(1), to: at(3), peak: 6}, {from: at(6), to: at(6), peak: 1}},
		},
		{
			name:   "NaN ends a period",
			values: samples(2, nan, 2),
			want:   []slowPeriod{{from: at(0), to: at(0), peak: 2}, {from: at(2), to: at(2), peak: 2}},
		},
		{
			name: "missing samples split a period",
			values: append(samples(2, 2),
				prometheustypes.SamplePair{Timestamp: prometheustypes.TimeFromUnixNano(at(10).UnixNano()), Value: 2}),
			want: []slowPeriod{{from: at(0), to: at(1), peak: 2}, {from: at(10), to: at(10), peak: 2}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := slowPeriods(tt.values)
			if len(got) != len(tt.want) {
				t.Fatalf("got %d periods %v, want %v", len(got), got, tt.want)
			}
			for i := range got {
				if !got[i].from.Equal(tt.want[i].from) || !got[i].to.Equal(tt.want[i].to) || got[i].peak != tt.want[i].peak {
					t.Errorf("period %d = %v, want %v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestIntervalsFromMetric(t *testing.T) {
	wal := diskMetrics[1]
	matrix := prometheustypes.Matrix{
		{
			Metric: prometheustypes.Metric{"pod": "etcd-master-0", "namespace": "openshift-etcd"},
			Values: samples(0, 2, 4, 2, 0),
		},
		{
			Metric: prometheustypes.Metric{"pod": "etcd-master-1", "namespace": "openshift-etcd"},
			Values: samples(0, 0, 0, 0, 1),
		},
		{
			Metric: prometheustypes.Metric{"pod": "etcd-master-2", "namespace": "openshift-etcd"},
			Values: samples(0, 0),
		},
	}
	intervals := intervalsFromMetric(wal, "1.024", 500*time.Millisecond, start, matrix)
	if len(intervals) != 2 {
		t.Fatalf("got %d intervals, want 2: %v", len(intervals), intervals)
	}
	first := intervals[0]
	if first.Source != monitorapi.SourceEtcdDiskWalFsyncDuration || first.Level != monitorapi.Warning {
		t.Errorf("unexpected source or level: %v", first)
	}
	// a window before the first slow sample would precede the run, so it starts at the beginning
	if !first.From.Equal(start) || !first.To.Equal(at(3)) {
		t.Errorf("interval %v - %v, want %v - %v", first.From, first.To, start, at(3))
	}
	annotations := first.Message.Annotations
	if annotations[annotationThreshold] != "1.024" || annotations[annotationHeartbeatInterval] != "500ms" || annotations[annotationPeakSlowOps] != "4" {
		t.Errorf("unexpected annotations %v", annotations)
	}
	if got := intervals[1].To.Sub(intervals[1].From); got != queryWindow {
		t.Errorf("single slow sample interval lasts %v, want %v", got, queryWindow)
	}
}
