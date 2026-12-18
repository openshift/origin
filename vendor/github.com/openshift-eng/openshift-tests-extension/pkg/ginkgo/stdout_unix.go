//go:build unix

package ginkgo

import (
	"fmt"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

var stdoutLock sync.Mutex

// withStdoutToStderr points file descriptor 1 at stderr while fn runs. OTE commands write machine readable
// output to stdout, but Ginkgo's reporter, the GinkgoWriter and the specs themselves write to stdout too.
// Upstream Ginkgo has no option to send those elsewhere.
func withStdoutToStderr(fn func()) {
	stdoutLock.Lock()
	defer stdoutLock.Unlock()

	saved, err := unix.Dup(1)
	if err != nil {
		fmt.Fprintf(os.Stderr, "unable to save stdout, Ginkgo output may mix with results: %v\n", err)
		fn()
		return
	}
	defer unix.Close(saved)
	if err := unix.Dup2(2, 1); err != nil {
		fmt.Fprintf(os.Stderr, "unable to redirect stdout, Ginkgo output may mix with results: %v\n", err)
		fn()
		return
	}
	defer func() {
		if err := unix.Dup2(saved, 1); err != nil {
			panic(fmt.Sprintf("unable to restore stdout: %v", err))
		}
	}()
	fn()
}
