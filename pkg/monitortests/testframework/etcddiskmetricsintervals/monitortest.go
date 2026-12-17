package etcddiskmetricsintervals

import (
	"context"
	"fmt"
	"strconv"
	"time"

	routeclient "github.com/openshift/client-go/route/clientset/versioned"
	"github.com/openshift/library-go/test/library/metrics"
	"github.com/openshift/origin/pkg/monitor/monitorapi"
	"github.com/openshift/origin/pkg/monitortestframework"
	"github.com/openshift/origin/pkg/monitortestlibrary/prometheus"
	"github.com/openshift/origin/pkg/test/ginkgo/junitapi"
	prometheusv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	prometheustypes "github.com/prometheus/common/model"
	"github.com/sirupsen/logrus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// diskMetric is an etcd disk latency histogram whose slow operations are recorded as intervals.
type diskMetric struct {
	name        string
	description string
	histogram   string
	source      monitorapi.IntervalSource
}

// An etcd member is harmed by a single slow disk operation, not by a high p99. A blocked WAL fsync or backend
// commit holds up the raft loop, so the leader stops sending heartbeats; once that passes twice the heartbeat
// interval etcd reports heartbeat failures, and longer stalls fail proposals and time out apiserver requests.
// A scan of 40 CI runs found heartbeat failures only near operations slower than twice the heartbeat
// interval (100ms on most platforms, 500ms on Azure), while the 5m p99 often stayed below even 50ms during
// multi-second stalls, because a few slow operations are far less than 1% of the total.
var diskMetrics = []diskMetric{
	{
		name:        "backend_commit",
		description: "disk backend commit",
		histogram:   "etcd_disk_backend_commit_duration_seconds",
		source:      monitorapi.SourceEtcdDiskCommitDuration,
	},
	{
		name:        "wal_fsync",
		description: "disk WAL fsync",
		histogram:   "etcd_disk_wal_fsync_duration_seconds",
		source:      monitorapi.SourceEtcdDiskWalFsyncDuration,
	},
}

// histogramBuckets are the upper bounds of etcd's disk duration histogram buckets, 1ms doubling to 8.192s.
var histogramBuckets = []string{"0.001", "0.002", "0.004", "0.008", "0.016", "0.032", "0.064", "0.128", "0.256", "0.512", "1.024", "2.048", "4.096", "8.192"}

const (
	// queryStep is the resolution of the range queries; with a 1m window each operation is seen by at least one sample.
	queryStep = 30 * time.Second
	// queryWindow is the window each sample counts slow operations over.
	queryWindow = time.Minute
	// maxSampleGap ends a slow period when samples are missing, for example while a member restarts.
	maxSampleGap = 2 * queryStep
	// defaultHeartbeatInterval is etcd's heartbeat interval when the etcd pods do not set one.
	defaultHeartbeatInterval = 100 * time.Millisecond

	annotationThreshold         monitorapi.AnnotationKey = "slow_op_threshold"
	annotationHeartbeatInterval monitorapi.AnnotationKey = "heartbeat_interval"
	annotationPeakSlowOps       monitorapi.AnnotationKey = "peak_slow_ops_per_minute"
)

// slowOpThreshold returns the smallest histogram bucket bound at or above twice the heartbeat interval, the
// operation duration from which etcd starts failing heartbeats.
func slowOpThreshold(heartbeat time.Duration) string {
	limit := 2 * heartbeat.Seconds()
	for _, bucket := range histogramBuckets {
		if bound, _ := strconv.ParseFloat(bucket, 64); bound >= limit {
			return bucket
		}
	}
	return histogramBuckets[len(histogramBuckets)-1]
}

// slowOpsQuery counts each member's operations slower than threshold over queryWindow.
func slowOpsQuery(metric diskMetric, threshold string) string {
	window := fmt.Sprintf("%ds", int(queryWindow.Seconds()))
	return fmt.Sprintf(`sum by (namespace, pod) (increase(%[1]s_count{job=~".*etcd.*"}[%[2]s])) - sum by (namespace, pod) (increase(%[1]s_bucket{job=~".*etcd.*",le="%[3]s"}[%[2]s]))`,
		metric.histogram, window, threshold)
}

// heartbeatInterval reads ETCD_HEARTBEAT_INTERVAL, in milliseconds, from the etcd pods.
func heartbeatInterval(ctx context.Context, kubeClient kubernetes.Interface) time.Duration {
	pods, err := kubeClient.CoreV1().Pods("openshift-etcd").List(ctx, metav1.ListOptions{LabelSelector: "app=etcd"})
	if err != nil {
		logrus.WithError(err).Warnf("unable to list etcd pods, assuming the default %v heartbeat interval", defaultHeartbeatInterval)
		return defaultHeartbeatInterval
	}
	for _, pod := range pods.Items {
		for _, container := range pod.Spec.Containers {
			if container.Name != "etcd" {
				continue
			}
			for _, env := range container.Env {
				if env.Name != "ETCD_HEARTBEAT_INTERVAL" {
					continue
				}
				if ms, err := strconv.Atoi(env.Value); err == nil && ms > 0 {
					return time.Duration(ms) * time.Millisecond
				}
			}
		}
	}
	return defaultHeartbeatInterval
}

type etcdDiskMetricsCollector struct {
	adminRESTConfig *rest.Config
	metrics         []diskMetric
}

func NewEtcdDiskMetricsCollector() monitortestframework.MonitorTest {
	return &etcdDiskMetricsCollector{metrics: diskMetrics}
}

func (w *etcdDiskMetricsCollector) PrepareCollection(ctx context.Context, adminRESTConfig *rest.Config, recorder monitorapi.RecorderWriter) error {
	return nil
}

func (w *etcdDiskMetricsCollector) StartCollection(ctx context.Context, adminRESTConfig *rest.Config, recorder monitorapi.RecorderWriter) error {
	w.adminRESTConfig = adminRESTConfig
	return nil
}

func (w *etcdDiskMetricsCollector) CollectData(ctx context.Context, storageDir string, beginning, end time.Time) (monitorapi.Intervals, []*junitapi.JUnitTestCase, error) {
	const testName = "[Monitor:etcd-disk-metrics-intervals][Jira:\"etcd\"] monitor test etcd-disk-metrics-intervals collection"
	logger := logrus.WithField("MonitorTest", "EtcdDiskMetricsCollector")

	intervals, err := w.buildIntervalsForEtcdDiskMetrics(ctx, w.adminRESTConfig, beginning)
	if err != nil {
		// Thanos queriers may temporarily lose connectivity to Prometheus sidecars after a
		// disruptive operation (e.g. CA rotation) that restarts TLS connections. Treat this
		// as a flake rather than a hard failure so disruptive test suites are not blocked.
		logger.WithError(err).Warn("failed during collection; recording as flake")
		return nil, []*junitapi.JUnitTestCase{
			{
				Name: testName,
				FailureOutput: &junitapi.FailureOutput{
					Output: fmt.Sprintf("failed during collection\n%v", err),
				},
			},
			// second entry with same name = flake pattern
			{Name: testName},
		}, nil
	}

	logger.Infof("collected %d etcd disk metrics intervals", len(intervals))
	return intervals, nil, nil
}

func (w *etcdDiskMetricsCollector) buildIntervalsForEtcdDiskMetrics(ctx context.Context, restConfig *rest.Config, startTime time.Time) ([]monitorapi.Interval, error) {
	logger := logrus.WithField("func", "buildIntervalsForEtcdDiskMetrics")
	kubeClient, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, err
	}
	routeClient, err := routeclient.NewForConfig(restConfig)
	if err != nil {
		return nil, err
	}

	_, err = kubeClient.CoreV1().Namespaces().Get(ctx, "openshift-monitoring", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return []monitorapi.Interval{}, nil
	} else if err != nil {
		return nil, err
	}

	prometheusClient, err := metrics.NewPrometheusClient(ctx, kubeClient, routeClient)
	if err != nil {
		return nil, err
	}

	if _, err := prometheus.EnsureThanosQueriersConnectedToPromSidecars(ctx, prometheusClient); err != nil {
		return nil, err
	}

	heartbeat := heartbeatInterval(ctx, kubeClient)
	threshold := slowOpThreshold(heartbeat)
	logger.Infof("recording etcd disk operations slower than %ss, twice the %v heartbeat interval", threshold, heartbeat)

	timeRange := prometheusv1.Range{
		Start: startTime,
		End:   time.Now(),
		Step:  queryStep,
	}

	var allIntervals []monitorapi.Interval
	for _, metric := range w.metrics {
		result, warnings, err := prometheusClient.QueryRange(ctx, slowOpsQuery(metric, threshold), timeRange)
		if err != nil {
			return nil, err
		}
		for _, warning := range warnings {
			logger.Warnf("%s metric query warning: %s", metric.name, warning)
		}
		matrix, ok := result.(prometheustypes.Matrix)
		if !ok {
			logger.WithField("type", result.Type()).Warning("unhandled prometheus value type received")
			continue
		}
		allIntervals = append(allIntervals, intervalsFromMetric(metric, threshold, heartbeat, startTime, matrix)...)
	}
	return allIntervals, nil
}

// intervalsFromMetric records an interval for each period a member had disk operations slower than threshold.
// Each sample counts the operations in the minute before it, so a period starts one window before its first
// sample, but not before beginning so that interval duration sums only count time within the run.
func intervalsFromMetric(metric diskMetric, threshold string, heartbeat time.Duration, beginning time.Time, matrix prometheustypes.Matrix) []monitorapi.Interval {
	var ret []monitorapi.Interval
	for _, series := range matrix {
		pod := string(series.Metric["pod"])
		locator := monitorapi.NewLocator().PodFromNames(string(series.Metric["namespace"]), pod, "")
		for _, period := range slowPeriods(series.Values) {
			from := period.from.Add(-queryWindow)
			if from.Before(beginning) {
				from = beginning
			}
			ret = append(ret, monitorapi.NewInterval(metric.source, monitorapi.Warning).
				Locator(locator).
				Message(monitorapi.NewMessage().
					Reason("SlowEtcdDiskOperations").
					HumanMessagef("etcd %s operations slower than %ss (twice the %v heartbeat interval) on pod %s, peak %.0f per minute",
						metric.description, threshold, heartbeat, pod, period.peak).
					WithAnnotation(annotationThreshold, threshold).
					WithAnnotation(annotationHeartbeatInterval, heartbeat.String()).
					WithAnnotation(annotationPeakSlowOps, fmt.Sprintf("%.0f", period.peak))).
				Display().
				Build(from, period.to))
		}
	}
	return ret
}

type slowPeriod struct {
	from, to time.Time
	peak     float64
}

// slowPeriods returns the runs of consecutive samples that counted at least one slow operation. increase()
// extrapolates, so a single operation can count as more or less than 1; anything from half an operation counts.
func slowPeriods(values []prometheustypes.SamplePair) []slowPeriod {
	var ret []slowPeriod
	var current *slowPeriod
	finish := func() {
		if current != nil {
			ret = append(ret, *current)
		}
		current = nil
	}
	for _, sample := range values {
		at, value := sample.Timestamp.Time(), float64(sample.Value)
		if current != nil && at.Sub(current.to) > maxSampleGap {
			finish()
		}
		// NaN compares false and ends the period
		if !(value >= 0.5) {
			finish()
			continue
		}
		if current == nil {
			current = &slowPeriod{from: at, to: at, peak: value}
			continue
		}
		current.to = at
		if value > current.peak {
			current.peak = value
		}
	}
	finish()
	return ret
}

func (*etcdDiskMetricsCollector) ConstructComputedIntervals(ctx context.Context, startingIntervals monitorapi.Intervals, recordedResources monitorapi.ResourcesMap, beginning, end time.Time) (monitorapi.Intervals, error) {
	return nil, nil
}

func (w *etcdDiskMetricsCollector) EvaluateTestsFromConstructedIntervals(ctx context.Context, finalIntervals monitorapi.Intervals) ([]*junitapi.JUnitTestCase, error) {
	// This monitor test is purely for data collection, not for generating test cases
	return nil, nil
}

func (*etcdDiskMetricsCollector) WriteContentToStorage(ctx context.Context, storageDir, timeSuffix string, finalIntervals monitorapi.Intervals, finalResourceState monitorapi.ResourcesMap) error {
	return nil
}

func (*etcdDiskMetricsCollector) Cleanup(ctx context.Context) error {
	return nil
}
