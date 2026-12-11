package extensions

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	"github.com/stretchr/testify/require"
)

// Only a planned multi-member unit is dispatched with --require-group (and the group's budget as
// --timeout). Ordinary name lists keep the legacy invocation.
func TestDispatchRequiresGroupOnlyForGroupedUnits(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args")
	b := fakeExtension(t, "echo \"$@\" > "+argsFile+"\necho '"+record("a", "passed")+"'\necho '"+record("b", "passed")+"'\n")
	args := func() string {
		data, err := os.ReadFile(argsFile)
		require.NoError(t, err)
		return strings.TrimSpace(string(data))
	}

	group := &extensiontests.Group{ID: "1"}
	members := extensiontests.ExtensionTestSpecs{{Name: "a", Group: group}, {Name: "b", Group: group}}
	results := b.RunTestSpecs(context.Background(), time.Minute, os.Environ(), members)
	require.Equal(t, "run-test --require-group --timeout=1m0s -n a -n b -o jsonl", args())
	require.Len(t, results, 2)
	require.Equal(t, "a", results[0].Name)
	require.Equal(t, "b", results[1].Name)

	b.RunTests(context.Background(), time.Minute, os.Environ(), "a", "b")
	require.Equal(t, "run-test -n a -n b -o jsonl", args())

	b.RunTests(context.Background(), time.Minute, os.Environ(), "a")
	require.Equal(t, "run-test -n a -o jsonl", args())
}

// A child that publishes every pass but has to be interrupted by the parent's deadline must not get credit:
// the deadline fails every member, and the published records stay in the output for diagnosis.
func TestGroupChildCannotClearParentTimeout(t *testing.T) {
	b := fakeExtension(t, "trap 'exit 0' INT\necho '"+record("a", "passed")+"'\necho '"+record("b", "passed")+"'\nwhile :; do sleep 0.05; done\n")
	group := &extensiontests.Group{ID: "1"}
	members := extensiontests.ExtensionTestSpecs{{Name: "a", Group: group}, {Name: "b", Group: group}}
	results := b.RunTestSpecs(context.Background(), 500*time.Millisecond, nil, members)
	require.Len(t, results, 2)
	for _, r := range results {
		require.Equal(t, extensiontests.ResultFailed, r.Result)
		require.Contains(t, r.Error, "context deadline exceeded")
		require.Contains(t, r.Output, record("b", "passed"))
	}
}
