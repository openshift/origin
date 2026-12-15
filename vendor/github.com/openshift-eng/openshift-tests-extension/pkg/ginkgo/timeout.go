package ginkgo

import (
	"context"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"

	ext "github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
)

var timeoutInNameRE = regexp.MustCompile(`\[Timeout:([^\]]+)\]`)

// specTimeout is the timeout OTE applies to each attempt of the spec: ExtensionTestSpec.Timeout, then a
// [Timeout:X] tag in its name, then def.
func specTimeout(spec *ext.ExtensionTestSpec, def time.Duration) time.Duration {
	if spec.Timeout > 0 {
		return spec.Timeout
	}
	if m := timeoutInNameRE.FindStringSubmatch(spec.Name); m != nil {
		if d, err := time.ParseDuration(m[1]); err == nil {
			return d
		}
	}
	return def
}

// abandonGracePeriod is how long a node may keep running past the spec's deadline, so it can clean up after
// itself, before it is abandoned. The spec fails either way.
const abandonGracePeriod = 30 * time.Second

// cleanupPeriod bounds each node that runs once an attempt has already failed or timed out. After a failure
// Ginkgo runs only cleanup nodes (AfterEach, DeferCleanup, AfterAll, ...), which deserve a chance to run
// even when the spec's own time is up.
const cleanupPeriod = 5 * time.Minute

// specTimeoutAroundNode enforces per spec timeouts with the upstream AroundNode decorator. Ginkgo has no
// suite wide default SpecTimeout, and its own timeouts only apply to nodes that take a context, which most
// specs' don't. Running each spec in its own process to kill it is what we are moving away from.
//
// Each attempt of a spec gets one deadline, set when its first node starts and shared by its setup and
// body nodes. A spec still running at its deadline fails even if it then returns; one that has not
// returned abandonGracePeriod later is abandoned. Nodes run after a failure get cleanupPeriod each.
func specTimeoutAroundNode(timeouts map[string]time.Duration) types.AroundNodeDecorator {
	return newSpecDeadlines(timeouts, time.Now).aroundNode()
}

type attemptKey struct {
	text    string
	attempt int
}

type specDeadlines struct {
	timeouts map[string]time.Duration
	now      func() time.Time

	lock      sync.Mutex
	deadlines map[attemptKey]time.Time
}

func newSpecDeadlines(timeouts map[string]time.Duration, now func() time.Time) *specDeadlines {
	return &specDeadlines{timeouts: timeouts, now: now, deadlines: map[attemptKey]time.Time{}}
}

// deadline returns the attempt's deadline, starting its clock on the attempt's first node. A worker runs
// one attempt at a time, so only the current attempt is kept.
func (d *specDeadlines) deadline(report types.SpecReport, timeout time.Duration) time.Time {
	key := attemptKey{text: report.FullText(), attempt: report.NumAttempts}
	d.lock.Lock()
	defer d.lock.Unlock()
	if deadline, ok := d.deadlines[key]; ok {
		return deadline
	}
	deadline := d.now().Add(timeout)
	d.deadlines = map[attemptKey]time.Time{key: deadline}
	return deadline
}

func (d *specDeadlines) aroundNode() types.AroundNodeDecorator {
	return ginkgo.AroundNode(func(ctx context.Context, body func(context.Context)) {
		report := ginkgo.CurrentSpecReport()
		timeout := d.timeouts[report.FullText()]
		if timeout <= 0 {
			body(ctx)
			return
		}
		deadline := d.deadline(report, timeout)

		if report.Failed() {
			// a cleanup node: the attempt already failed, possibly by timing out
			if returned, _ := runNodeUntil(ctx, body, d.now().Add(cleanupPeriod), d.now); !returned {
				ginkgo.Fail(fmt.Sprintf("cleanup did not return within %s and was abandoned", cleanupPeriod+abandonGracePeriod))
			}
			return
		}
		if !d.now().Before(deadline) {
			// time ran out between nodes: still give this node, possibly a cleanup node, a bounded run
			runNodeUntil(ctx, body, d.now().Add(cleanupPeriod), d.now)
			ginkgo.Fail(fmt.Sprintf("spec timed out after %s", timeout))
			return
		}

		returned, finished := runNodeUntil(ctx, body, deadline, d.now)
		switch {
		case !returned:
			ginkgo.Fail(fmt.Sprintf("spec timed out after %s; it did not return within %s of its deadline and was abandoned", timeout, abandonGracePeriod))
		case finished.Before(deadline) || ctx.Err() != nil:
			// finished in time, or Ginkgo itself interrupted it and reports that
		default:
			ginkgo.Fail(fmt.Sprintf("spec timed out after %s", timeout))
		}
	})
}

// runNodeUntil runs body with a context that ends at deadline. It waits for body to return until
// abandonGracePeriod after the deadline, or for as long as it takes when Ginkgo cancels ctx itself, and
// reports whether it returned and when.
func runNodeUntil(ctx context.Context, body func(context.Context), deadline time.Time, now func() time.Time) (bool, time.Time) {
	nodeCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	var finished time.Time
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { finished = now() }()
		// failures and panics in body are recorded against the spec, as they would be inline
		defer ginkgo.GinkgoRecover()
		body(nodeCtx)
	}()

	select {
	case <-done:
		return true, finished
	case <-nodeCtx.Done():
	}
	if ctx.Err() != nil {
		// Ginkgo interrupted or timed out the node itself and is handling it
		<-done
		return true, finished
	}
	select {
	case <-done:
		return true, finished
	case <-time.After(abandonGracePeriod):
		return false, time.Time{}
	}
}
