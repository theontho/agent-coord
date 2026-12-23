//go:build darwin

package main

import "testing"

func TestDarwinCoreCounts(t *testing.T) {
	// 3-tier Apple Silicon (e.g. M6: 2 Super + 4 Performance + 6 Efficiency).
	counts, hybrid := darwinCoreCounts(12, []uint32{2, 4, 6})
	if counts != (coreCounts{fast: 2, total: 12}) || !hybrid {
		t.Fatalf("3-tier M6: got %+v hybrid=%v", counts, hybrid)
	}
	// 2-tier Apple Silicon (e.g. M-series: 6 Performance + 4 Efficiency).
	counts, hybrid = darwinCoreCounts(10, []uint32{6, 4})
	if counts != (coreCounts{fast: 6, total: 10}) || !hybrid {
		t.Fatalf("2-tier: got %+v hybrid=%v", counts, hybrid)
	}
	// Single-tier (uniform Intel or VM).
	counts, hybrid = darwinCoreCounts(8, []uint32{8})
	if counts != (coreCounts{fast: 8, total: 8}) || hybrid {
		t.Fatalf("uniform: got %+v hybrid=%v", counts, hybrid)
	}
	// Missing or invalid perflevel0 falls back to uniform total.
	counts, hybrid = darwinCoreCounts(8, nil)
	if counts != (coreCounts{fast: 8, total: 8}) || hybrid {
		t.Fatalf("missing levels: got %+v hybrid=%v", counts, hybrid)
	}
	counts, hybrid = darwinCoreCounts(8, []uint32{16})
	if counts != (coreCounts{fast: 8, total: 8}) || hybrid {
		t.Fatalf("oversized level0: got %+v hybrid=%v", counts, hybrid)
	}
	// Unreadable perflevel0 with readable slower levels must fall back to uniform total.
	counts, hybrid = darwinCoreCounts(12, []uint32{0, 4, 6})
	if counts != (coreCounts{fast: 12, total: 12}) || hybrid {
		t.Fatalf("missing level0: got %+v hybrid=%v", counts, hybrid)
	}
	// Live host smoke test.
	live := platformCPUTopology(cpuTopology{}, nil)
	if live.counts.total <= 0 || live.counts.fast <= 0 || live.counts.fast > live.counts.total {
		t.Fatalf("live topology invalid: %+v", live.counts)
	}
}
