package extensiontests

import (
	"fmt"
	"regexp"
	"time"
)

var timeoutTagRE = regexp.MustCompile(`\[Timeout:([^\]]*)\]`)

// TimeoutFromName returns the duration of the [Timeout:X] tag in a test name, which overrides the timeout
// an orchestrator would otherwise give the test. ok is false when the name has no such tag. Orchestrators
// and OTE share this so a tag means the same thing however the test is run.
func TimeoutFromName(name string) (timeout time.Duration, ok bool, err error) {
	matches := timeoutTagRE.FindAllStringSubmatch(name, -1)
	switch {
	case len(matches) == 0:
		return 0, false, nil
	case len(matches) > 1:
		return 0, false, fmt.Errorf("test name has %d [Timeout:X] tags, expected at most one", len(matches))
	}
	timeout, err = time.ParseDuration(matches[0][1])
	if err != nil {
		return 0, false, fmt.Errorf("invalid [Timeout:%s] tag: %w", matches[0][1], err)
	}
	if timeout <= 0 {
		return 0, false, fmt.Errorf("invalid [Timeout:%s] tag: timeout must be positive", matches[0][1])
	}
	return timeout, true, nil
}

// EffectiveTimeout is the timeout for one attempt of the spec when the caller has not chosen one: Timeout,
// then a [Timeout:X] tag in its name, then def. A malformed tag is ignored here; verify reports it.
func (spec *ExtensionTestSpec) EffectiveTimeout(def time.Duration) time.Duration {
	if spec.Timeout > 0 {
		return spec.Timeout
	}
	if timeout, ok, err := TimeoutFromName(spec.Name); ok && err == nil {
		return timeout
	}
	return def
}
