package etcddiskmetricsintervals

import (
	"math"
	"testing"
	"time"

	prometheustypes "github.com/prometheus/common/model"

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

func TestHighPeriods(t *testing.T) {
	nan := math.NaN()
	tests := []struct {
		name   string
		values []prometheustypes.SamplePair
		want   []highPeriod
	}{
		{
			name:   "spike shorter than the minimum is ignored",
			values: samples(0.01, 0.2, 0.2, 0.2, 0.01),
		},
		{
			name:   "period of exactly the minimum is recorded with its peak",
			values: samples(0.01, 0.06, 0.09, 0.3, 0.07, 0.06, 0.01),
			want:   []highPeriod{{from: at(1), to: at(5), peak: 0.3}},
		},
		{
			name:   "NaN ends a period",
			values: samples(0.06, 0.06, 0.06, 0.06, 0.06, nan, 0.06, 0.06),
			want:   []highPeriod{{from: at(0), to: at(4), peak: 0.06}},
		},
		{
			name:   "period running to the end of the query is recorded",
			values: samples(0.01, 0.06, 0.06, 0.06, 0.06, 0.06),
			want:   []highPeriod{{from: at(1), to: at(5), peak: 0.06}},
		},
		{
			name: "missing samples split a period",
			values: append(samples(0.06, 0.06, 0.06, 0.06, 0.06),
				prometheustypes.SamplePair{Timestamp: prometheustypes.TimeFromUnixNano(at(10).UnixNano()), Value: 0.06}),
			want: []highPeriod{{from: at(0), to: at(4), peak: 0.06}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := highPeriods(tt.values, 0.05)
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
			// 3.5m above warning, 2m of it above critical
			Values: samples(0.01, 0.06, 0.08, 0.09, 0.1, 0.08, 0.08, 0.06, 0.06, 0.01),
		},
		{
			Metric: prometheustypes.Metric{"pod": "etcd-master-1", "namespace": "openshift-etcd"},
			Values: samples(0.01, 0.06, 0.06, 0.06, 0.06, 0.06, 0.01),
		},
		{
			Metric: prometheustypes.Metric{"pod": "etcd-master-2", "namespace": "openshift-etcd"},
			Values: samples(0.01, 0.01),
		},
	}
	got := map[monitorapi.IntervalSource]time.Duration{}
	for _, interval := range intervalsFromMetric(wal, matrix) {
		got[interval.Source] += interval.To.Sub(interval.From)
		critical := interval.Source == monitorapi.SourceEtcdDiskWalFsyncDurationCritical
		if critical != (interval.Level == monitorapi.Error) ||
			critical != (interval.Message.Annotations[monitorapi.AnnotationSeverity] == severityCritical) {
			t.Errorf("critical intervals should be errors with the critical source, warnings warnings: %v", interval)
		}
	}
	want := map[monitorapi.IntervalSource]time.Duration{
		monitorapi.SourceEtcdDiskWalFsyncDuration:         210*time.Second + 120*time.Second,
		monitorapi.SourceEtcdDiskWalFsyncDurationCritical: 120 * time.Second,
	}
	if len(got) != len(want) {
		t.Errorf("got durations by source %v, want %v", got, want)
	}
	for source, duration := range want {
		if got[source] != duration {
			t.Errorf("%s total = %v, want %v", source, got[source], duration)
		}
	}
}
