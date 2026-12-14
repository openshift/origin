package ginkgo

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"

	ext "github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
)

var timeoutInNameRE = regexp.MustCompile(`\[Timeout:([^\]]+)\]`)

// specTimeout is the timeout OTE applies to each node of the spec: ExtensionTestSpec.Timeout, then a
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

// abandonGracePeriod is how long a node may keep running after its context is cancelled before it is failed.
const abandonGracePeriod = 30 * time.Second

// specTimeoutAroundNode enforces per spec timeouts with the upstream AroundNode decorator. Ginkgo has no
// suite wide default SpecTimeout, and running each spec in its own process to kill it is what we are
// moving away from. Each node gets a context with the spec's deadline; a node that has not returned
// abandonGracePeriod after the deadline is failed and abandoned, as Ginkgo does with its own timeouts.
func specTimeoutAroundNode(timeouts map[string]time.Duration) types.AroundNodeDecorator {
	return ginkgo.AroundNode(func(ctx context.Context, body func(context.Context)) {
		timeout := timeouts[ginkgo.CurrentSpecReport().FullText()]
		if timeout <= 0 {
			body(ctx)
			return
		}
		nodeCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		done := make(chan struct{})
		go func() {
			defer close(done)
			// failures and panics in body are recorded against the spec, as they would be inline
			defer ginkgo.GinkgoRecover()
			body(nodeCtx)
		}()

		select {
		case <-done:
			return
		case <-nodeCtx.Done():
		}
		if ctx.Err() != nil {
			// Ginkgo itself interrupted or timed out the node and is handling it
			<-done
			return
		}
		select {
		case <-done:
			return
		case <-time.After(abandonGracePeriod):
		}
		ginkgo.Fail(fmt.Sprintf("spec timed out after %s; the node did not return within %s of its context being cancelled and was abandoned", timeout, abandonGracePeriod))
	})
}
