package ginkgo

import (
	"context"
	"time"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
)

// SpawnProcessToRunTestWithEnv is like SpawnProcessToRunTest but merges extra
// environment variables into the child process on top of os.Environ().
// A nil or empty env inherits the parent environment plus SpawnedChildEnv.
func SpawnProcessToRunTestWithEnv(ctx context.Context, testName string, timeout time.Duration, env map[string]string) *extensiontests.ExtensionTestResult {
	return extensiontests.SpawnProcessToRunTestWithEnv(ctx, testName, timeout, env)
}

// SpawnProcessToRunTest runs one test in a child `run-test` process of the current binary.
func SpawnProcessToRunTest(ctx context.Context, testName string, timeout time.Duration) *extensiontests.ExtensionTestResult {
	return extensiontests.SpawnProcessToRunTest(ctx, testName, timeout)
}
