package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	step1    = "[sig-proof] expensive shared setup step 1 uses the fixture"
	step2    = "[sig-proof] expensive shared setup step 2 uses the fixture"
	step3    = "[sig-proof] expensive shared setup step 3 uses the fixture"
	parallel = "[sig-proof] parallel work independent test 1"
	worker1  = "[ginkgo-native] OTE AfterAll hook on worker process 1"
)

// TestNativeRuns runs the proof extension through run-native and the real ginkgo CLI, and checks that every
// outcome is accounted for: what each spec reports, suite failures, the exit code and fixture lifetimes.
func TestNativeRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the proof extension")
	}
	binary := filepath.Join(t.TempDir(), "proof")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("building the proof extension: %v\n%s", err, out)
	}

	tests := []struct {
		name      string
		env       []string
		args      []string
		specs     []string
		namesFile string // passed with --names-file, for timeouts set by an orchestrator
		want      map[string]string
		wantError []string // substrings of the named results' errors
		wantExit  bool     // run-native exits non-zero
		events    map[string]int
	}{
		{
			name:   "ordered steps share one fixture, whatever order they are requested in",
			args:   []string{"--procs=2", "--seed=42"},
			specs:  []string{step3, step1, step2},
			want:   map[string]string{step1: "passed", step2: "passed", step3: "passed"},
			events: map[string]int{"BeforeAll: creating expensive fixture": 1, "AfterAll: tearing down expensive fixture": 1},
		},
		{
			name:     "a failed ordered step skips the rest and still tears down",
			env:      []string{"PROOF_FAIL_STEP=1"},
			args:     []string{"--procs=2", "--seed=42"},
			specs:    []string{step3, step1, step2},
			want:     map[string]string{step1: "failed", step2: "skipped", step3: "skipped"},
			wantExit: true,
			events:   map[string]int{"BeforeAll: creating expensive fixture": 1, "AfterAll: tearing down expensive fixture": 1},
		},
		{
			name:  "clean run",
			args:  []string{"--procs=1"},
			specs: []string{parallel},
			want:  map[string]string{parallel: "passed"},
		},
		{
			name:      "a teardown panic after the last spec fails the run",
			env:       []string{"PROOF_TEARDOWN_PANIC=1"},
			args:      []string{"--procs=1"},
			specs:     []string{parallel},
			want:      map[string]string{parallel: "passed", worker1: "failed"},
			wantError: []string{"cleanup failed"},
			wantExit:  true,
		},
		{
			name:      "a worker exiting during teardown fails the run",
			env:       []string{"PROOF_TEARDOWN_EXIT=1"},
			args:      []string{"--procs=1"},
			specs:     []string{parallel},
			want:      map[string]string{parallel: "passed", "[ginkgo-native] worker process 1": "failed"},
			wantError: []string{"without finishing its teardown"},
			wantExit:  true,
		},
		{
			name: "timeouts cover setup, ignore a late return, and leave cleanup to run",
			args: []string{"--procs=2"},
			specs: []string{
				"[sig-proof] timeouts ignores its context past its deadline [Timeout:300ms]",
				"[sig-proof] timeouts returns as soon as its context ends [Timeout:300ms]",
				"[sig-proof] timeouts finishes within its deadline [Timeout:5s]",
				"[sig-proof] timeouts with slow setup exceeds its deadline only with setup included [Timeout:1s]",
				"[sig-proof] timeouts with cleanup still cleans up after its deadline [Timeout:300ms]",
			},
			want: map[string]string{
				"[sig-proof] timeouts ignores its context past its deadline [Timeout:300ms]":                      "failed",
				"[sig-proof] timeouts returns as soon as its context ends [Timeout:300ms]":                        "failed",
				"[sig-proof] timeouts finishes within its deadline [Timeout:5s]":                                  "passed",
				"[sig-proof] timeouts with slow setup exceeds its deadline only with setup included [Timeout:1s]": "failed",
				"[sig-proof] timeouts with cleanup still cleans up after its deadline [Timeout:300ms]":            "failed",
			},
			wantError: []string{"timed out"},
			wantExit:  true,
			events:    map[string]int{"cleanup after timeout": 1},
		},
		{
			name: "timeouts in the names file override the tests' own",
			args: []string{"--procs=2"},
			namesFile: "[sig-proof] timeouts ignores its context past its deadline [Timeout:300ms]\t5s\n" +
				"[sig-proof] timeouts finishes within its deadline [Timeout:5s]\t10ms\n",
			want: map[string]string{
				"[sig-proof] timeouts ignores its context past its deadline [Timeout:300ms]": "passed",
				"[sig-proof] timeouts finishes within its deadline [Timeout:5s]":             "failed",
			},
			wantError: []string{"timed out after 10ms"},
			wantExit:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			events := filepath.Join(t.TempDir(), "events")
			args := append([]string{"run-native", "-o", "jsonl"}, tt.args...)
			if tt.namesFile != "" {
				namesFile := filepath.Join(t.TempDir(), "names")
				if err := os.WriteFile(namesFile, []byte(tt.namesFile), 0o644); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--names-file", namesFile)
			}
			for _, spec := range tt.specs {
				args = append(args, "-n", spec)
			}
			cmd := exec.Command(binary, args...)
			cmd.Env = append(append(os.Environ(), "PROOF_LOG="+events), tt.env...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if (err != nil) != tt.wantExit {
				t.Errorf("run-native exit error = %v, want an error: %v\nstderr:\n%s", err, tt.wantExit, stderr.String())
			}

			got, errs := map[string]string{}, map[string]string{}
			scanner := bufio.NewScanner(&stdout)
			scanner.Buffer(make([]byte, 1024*1024), 64*1024*1024)
			for scanner.Scan() {
				var res struct{ Name, Result, Error string }
				if json.Unmarshal(scanner.Bytes(), &res) != nil || res.Name == "" {
					continue
				}
				if _, dup := got[res.Name]; dup {
					t.Errorf("duplicate result for %s", res.Name)
				}
				got[res.Name], errs[res.Name] = res.Result, res.Error
			}
			if len(got) != len(tt.want) {
				t.Errorf("got %d results %v, want %v", len(got), got, tt.want)
			}
			for name, result := range tt.want {
				if got[name] != result {
					t.Errorf("%s: got %q, want %q", name, got[name], result)
				}
				if result == "failed" {
					for _, want := range tt.wantError {
						if !strings.Contains(errs[name], want) {
							t.Errorf("%s: error %q does not mention %q", name, errs[name], want)
						}
					}
				}
			}

			log, _ := os.ReadFile(events)
			for event, count := range tt.events {
				if n := strings.Count(string(log), event); n != count {
					t.Errorf("event %q happened %d times, want %d\n%s", event, n, count, log)
				}
			}
		})
	}
}

// TestOrderedGroups checks the groups list reports: the same for every spec in one Ordered container,
// different for different containers, and none for specs outside them.
func TestOrderedGroups(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and lists the proof extension")
	}
	binary := filepath.Join(t.TempDir(), "proof")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("building the proof extension: %v\n%s", err, out)
	}
	out, err := exec.Command(binary, "list", "-o", "jsonl").Output()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	groups := map[string]string{}
	scanner := bufio.NewScanner(bytes.NewReader(out))
	scanner.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for scanner.Scan() {
		var spec struct{ Name, OrderedGroup string }
		if json.Unmarshal(scanner.Bytes(), &spec) == nil && spec.Name != "" {
			groups[spec.Name] = spec.OrderedGroup
		}
	}

	const p = "[sig-proof] grouping "
	same := [][]string{
		{step1, step2, step3},
		{p + "first a", p + "first b"},
		{p + "helper one built by a helper a", p + "helper one built by a helper b"},
		{p + "helper two built by a helper a", p + "helper two built by a helper b"},
		// the wrapper holds nothing but Ordered containers, so they share one group: never split, at worst merged
		{p + "wrapper inner one a", p + "wrapper inner two a"},
	}
	seen := map[string]string{}
	for _, names := range same {
		group := groups[names[0]]
		if group == "" {
			t.Errorf("%s: no ordered group", names[0])
			continue
		}
		for _, name := range names[1:] {
			if groups[name] != group {
				t.Errorf("%s: group %q, want %q like %s", name, groups[name], group, names[0])
			}
		}
		if other, dup := seen[group]; dup {
			t.Errorf("%s and %s share group %q", names[0], other, group)
		}
		seen[group] = names[0]
	}
	if second := groups[p+"second a"]; second == "" || seen[second] != "" {
		t.Errorf("%s: group %q, want its own", p+"second a", second)
	}
	for _, name := range []string{p + "unordered", parallel} {
		if groups[name] != "" {
			t.Errorf("%s: group %q, want none", name, groups[name])
		}
	}
}
