package legacyetcdmonitortests

import (
	"strings"
	"testing"
	"time"

	"github.com/openshift/origin/pkg/monitor/monitorapi"
)

func TestSlowFdatasyncSkipsIndividualStallIntervals(t *testing.T) {
	now := time.Now()
	batched := monitorapi.NewInterval(monitorapi.SourceEtcdLog, monitorapi.Warning).
		Message(monitorapi.NewMessage().HumanMessage("slow fdatasync")).Build(now, now.Add(time.Minute))
	stall := monitorapi.NewInterval(monitorapi.SourceEtcdLog, monitorapi.Warning).
		Message(monitorapi.NewMessage().Reason(monitorapi.EtcdSlowFdatasync).HumanMessage("slow fdatasync took 3.6s")).
		Build(now, now.Add(3*time.Second))

	junits := testEtcdShouldNotLogSlowFdataSyncs(monitorapi.Intervals{batched, stall})
	if len(junits) != 2 || junits[0].FailureOutput == nil {
		t.Fatalf("expected a flake, got %v", junits)
	}
	if !strings.Contains(junits[0].FailureOutput.Output, "a slow fdatasync 1 times") {
		t.Errorf("expected the stall to be counted once, got:\n%s", junits[0].FailureOutput.Output)
	}
}
