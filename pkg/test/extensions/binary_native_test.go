package extensions

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
)

func passed(name string) string {
	return `{"name":"` + name + `","result":"passed"}`
}

func failed(name string) string {
	return `{"name":"` + name + `","result":"failed","error":"boom"}`
}

func TestRunNativeAccountsForEveryOutcome(t *testing.T) {
	suiteFailure := NativeSuiteFailurePrefix + " run-native"
	tests := []struct {
		name   string
		script string
		want   map[string]string
	}{
		{
			name:   "all pass, clean exit",
			script: "echo '" + passed("a") + "'; echo '" + passed("b") + "'",
			want:   map[string]string{"a": "passed", "b": "passed"},
		},
		{
			name:   "all pass, unexplained exit 1",
			script: "echo '" + passed("a") + "'; echo '" + passed("b") + "'; exit 1",
			want:   map[string]string{"a": "passed", "b": "passed", suiteFailure: "failed"},
		},
		{
			name:   "a failing test explains the exit",
			script: "echo '" + passed("a") + "'; echo '" + failed("b") + "'; exit 1",
			want:   map[string]string{"a": "passed", "b": "failed"},
		},
		{
			name: "a reported suite failure explains the exit and is not duplicated",
			script: "echo '" + passed("a") + "'; echo '" + passed("b") + "'; echo '" +
				failed(NativeSuiteFailurePrefix+" OTE AfterAll hook on worker process 1") + "'; exit 1",
			want: map[string]string{"a": "passed", "b": "passed", NativeSuiteFailurePrefix + " OTE AfterAll hook on worker process 1": "failed"},
		},
		{
			name:   "a crash before the last result fails only the missing test",
			script: "echo '" + passed("a") + "'; exit 2",
			want:   map[string]string{"a": "passed", "b": "failed"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := runFakeNative(t, tt.script, []string{"a", "b"})
			if len(got) != len(tt.want) {
				t.Fatalf("got results %v, want %v", got, tt.want)
			}
			for name, result := range tt.want {
				if got[name] != result {
					t.Errorf("%s: got %q, want %q (all: %v)", name, got[name], result, got)
				}
			}
		})
	}
}

func runFakeNative(t *testing.T, script string, names []string) map[string]string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tests-ext")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	b := &TestBinary{binaryPath: path, info: &Extension{}}
	got := map[string]string{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := b.RunNative(ctx, nil, NativeRunOptions{Procs: 1}, names, func(r *ExtensionTestResult) {
		if _, dup := got[r.Name]; dup {
			t.Errorf("duplicate result for %s", r.Name)
		}
		got[r.Name] = string(r.Result)
	})
	if err != nil {
		t.Fatalf("RunNative: %v", err)
	}
	return got
}

func TestReadNativeResultsStopsOnAnOverlongLine(t *testing.T) {
	input := passed("a") + "\n" + `{"name":"b","result":"passed","output":"` + strings.Repeat("x", 4096) + `"}` + "\n" + passed("c") + "\n"
	var names []string
	err := readNativeResults(strings.NewReader(input), 1024, func(r *ExtensionTestResult) {
		names = append(names, r.Name)
	})
	if err == nil {
		t.Fatal("expected an error for a line over the limit")
	}
	if strings.Join(names, ",") != "a" {
		t.Fatalf("expected only the results before the bad line, got %v", names)
	}
}

// A child that keeps writing after the parent stops reading must not hang the run.
func TestRunNativeDoesNotHangWhenResultsCannotBeRead(t *testing.T) {
	defer func(limit int) { maxNativeResultLine = limit }(maxNativeResultLine)
	maxNativeResultLine = 1024
	path := filepath.Join(t.TempDir(), "tests-ext")
	// one overlong line, then far more output than a pipe buffers
	script := "printf '{\"name\":\"a\",\"result\":\"passed\",\"output\":\"'; head -c 4096 /dev/zero | tr '\\0' x; echo '\"}'; " +
		"head -c 1000000 /dev/zero | tr '\\0' y; echo"
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	b := &TestBinary{binaryPath: path, info: &Extension{}}
	got := map[string]string{}
	done := make(chan error, 1)
	go func() {
		done <- b.RunNative(context.Background(), nil, NativeRunOptions{Procs: 1}, []string{"a"}, func(r *ExtensionTestResult) {
			got[r.Name] = string(r.Result)
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunNative: %v", err)
		}
	case <-time.After(2 * time.Minute):
		t.Fatal("RunNative hung after failing to read results")
	}
	if got["a"] != string(extensiontests.ResultFailed) || got[NativeSuiteFailurePrefix+" run-native"] != string(extensiontests.ResultFailed) {
		t.Fatalf("expected the unread test and the run to fail, got %v", got)
	}
}

// run-native must get the timeouts origin gives each test, which may differ from what the binary would pick.
func TestRunNativePassesEachTestsTimeout(t *testing.T) {
	dir := t.TempDir()
	copied := filepath.Join(dir, "names")
	path := filepath.Join(dir, "tests-ext")
	script := `#!/bin/sh
while [ $# -gt 0 ]; do
  if [ "$1" = "--names-file" ]; then cp "$2" ` + copied + `; fi
  shift
done
echo '` + passed("a") + `'; echo '` + passed("b") + `'
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	b := &TestBinary{binaryPath: path, info: &Extension{}}
	opts := NativeRunOptions{Procs: 1, SpecTimeout: 15 * time.Minute, Timeouts: map[string]time.Duration{"a": 30 * time.Minute, "b": 15 * time.Minute}}
	if err := b.RunNative(context.Background(), nil, opts, []string{"a", "b"}, func(*ExtensionTestResult) {}); err != nil {
		t.Fatalf("RunNative: %v", err)
	}
	got, err := os.ReadFile(copied)
	if err != nil {
		t.Fatal(err)
	}
	if want := "a\t30m0s\nb\t15m0s\n"; string(got) != want {
		t.Fatalf("names file = %q, want %q", got, want)
	}
}
