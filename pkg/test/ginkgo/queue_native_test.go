package ginkgo

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAllocateProcs(t *testing.T) {
	tests := []struct {
		name        string
		counts      []int
		parallelism int
		expected    []int
	}{
		{name: "no groups", counts: nil, parallelism: 30, expected: []int{}},
		{name: "single group", counts: []int{100}, parallelism: 30, expected: []int{30}},
		{name: "single group fewer tests than slots", counts: []int{5}, parallelism: 30, expected: []int{5}},
		{name: "proportional split", counts: []int{300, 100}, parallelism: 4, expected: []int{3, 1}},
		{
			// gcp-ovn shaped: two big binaries, one medium, many tiny ones
			name:        "minimums are taken back from big groups",
			counts:      []int{1703, 690, 101, 43, 27, 14, 14, 10, 7, 6, 6, 5, 4, 2, 1, 1, 1},
			parallelism: 30,
			expected:    []int{11, 4, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1},
		},
		{name: "more groups than slots", counts: []int{10, 10, 10, 10}, parallelism: 2, expected: []int{1, 1, 1, 1}},
		{name: "leftovers go to most loaded", counts: []int{10, 10, 1}, parallelism: 10, expected: []int{5, 4, 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := allocateProcs(tt.counts, tt.parallelism)
			if len(got) != len(tt.expected) {
				t.Fatalf("expected %v, got %v", tt.expected, got)
			}
			sum := 0
			for i := range got {
				if got[i] != tt.expected[i] {
					t.Fatalf("expected %v, got %v", tt.expected, got)
				}
				sum += got[i]
			}
			if len(tt.counts) <= tt.parallelism && sum > tt.parallelism {
				t.Fatalf("allocated %d processes, more than parallelism %d", sum, tt.parallelism)
			}
		})
	}
}

func TestRunGroupsRespectsParallelism(t *testing.T) {
	tests := []struct {
		name        string
		counts      []int
		parallelism int
	}{
		{name: "fewer groups than slots", counts: []int{50, 20, 5, 1, 1}, parallelism: 10},
		{name: "more groups than slots", counts: []int{3, 3, 3, 3, 3, 3}, parallelism: 2},
		{name: "one slot", counts: []int{5, 5}, parallelism: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var running, peak atomic.Int64
			var lock sync.Mutex
			ran := 0
			var groups []nativeGroup
			for _, c := range tt.counts {
				groups = append(groups, nativeGroup{tests: make([]*testCase, c), run: func(procs int) {
					now := running.Add(int64(procs))
					for {
						old := peak.Load()
						if now <= old || peak.CompareAndSwap(old, now) {
							break
						}
					}
					time.Sleep(10 * time.Millisecond)
					running.Add(-int64(procs))
					lock.Lock()
					ran++
					lock.Unlock()
				}})
			}
			runGroups(groups, tt.parallelism)
			if ran != len(tt.counts) {
				t.Fatalf("expected %d groups to run, %d ran", len(tt.counts), ran)
			}
			if peak.Load() > int64(tt.parallelism) {
				t.Fatalf("peak of %d concurrent processes exceeded parallelism %d", peak.Load(), tt.parallelism)
			}
		})
	}
}
