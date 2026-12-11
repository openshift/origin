package extensions

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	"github.com/stretchr/testify/require"
)

func record(name, result string) string {
	return fmt.Sprintf(`{"name":%q,"result":%q,"lifecycle":"blocking","duration":1,"startTime":null,"endTime":null,"output":""}`, name, result)
}

// fakeExtension writes a shell script that stands in for an extension binary.
func fakeExtension(t *testing.T, script string) *TestBinary {
	t.Helper()
	path := filepath.Join(t.TempDir(), "extension")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755))
	return &TestBinary{binaryPath: path, info: &Extension{}}
}

// A child that exits unsuccessfully can't be trusted to have passed, and the failure keeps the
// listed lifecycle.
func TestSingletonWithUnsuccessfulExit(t *testing.T) {
	member := &extensiontests.ExtensionTestSpec{Name: "a", Lifecycle: extensiontests.LifecycleInforming}
	for _, tt := range []struct{ name, stdout, diagnostic string }{
		{"reported pass", record("a", "passed"), "exited unsuccessfully"},
		{"no record", `{"severity":"info"}`, "did not produce a result"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := fakeExtension(t, "echo '"+tt.stdout+"'\nexit 3\n")
			results := b.RunTestSpecs(context.Background(), time.Minute, nil, extensiontests.ExtensionTestSpecs{member})
			require.Len(t, results, 1)
			require.Equal(t, member.Lifecycle, results[0].Lifecycle)
			require.Equal(t, extensiontests.ResultFailed, results[0].Result)
			require.Contains(t, results[0].Error, tt.diagnostic)
			require.Contains(t, results[0].Error, "exit status 3")
		})
	}
}

// Results are returned in member order, one slot per member, so callers can apply them by position.
func TestInMemberOrder(t *testing.T) {
	result := func(name string) *ExtensionTestResult {
		return &ExtensionTestResult{ExtensionTestResult: &extensiontests.ExtensionTestResult{Name: name}}
	}
	names := func(results []*ExtensionTestResult) []string {
		var out []string
		for _, r := range results {
			if r == nil {
				out = append(out, "<nil>")
				continue
			}
			out = append(out, r.Name)
		}
		return out
	}
	members := extensiontests.ExtensionTestSpecs{{Name: "a"}, {Name: "b"}}
	tests := []struct {
		name    string
		results []string
		want    []string
	}{
		{name: "reordered like the members", results: []string{"b", "a"}, want: []string{"a", "b"}},
		{name: "unrequested results go last", results: []string{"x", "b", "a"}, want: []string{"a", "b", "x"}},
		{name: "a member without a result keeps its slot", results: []string{"b"}, want: []string{"<nil>", "b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var in []*ExtensionTestResult
			for _, n := range tt.results {
				in = append(in, result(n))
			}
			require.Equal(t, tt.want, names(inMemberOrder(members, in)))
		})
	}
}
